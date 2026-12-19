// Package config loads the operator's configuration file: how long to keep
// finished incidents, how many may be open, and which webhook sources exist.
package config

import (
	"fmt"
	"net/url"
	"os"
	"path"
	"regexp"
	"strings"
	"time"

	"github.com/meal/olorin/internal/yamlfile"
	"go.yaml.in/yaml/v4"
	"k8s.io/apimachinery/pkg/util/validation"
)

// maxStoredLabels bounds how many alert label keys a source may store.
const maxStoredLabels = 16

// serviceName bounds a service name to characters that are safe to substitute
// into a query as plain text: no quotes, braces or whitespace.
var serviceName = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9_.-]{0,61}[A-Za-z0-9])?$`)

// Config is the validated operator configuration.
type Config struct {
	Retention        time.Duration
	MaxOpenIncidents int
	Sources          []Source
	// Prometheus is nil when the file has no evidence.prometheus block.
	Prometheus *Prometheus
	// Advisor is nil when the file has no advisor block.
	Advisor *Advisor
	// Triage is nil unless the file has a triage block with enabled: true.
	Triage *Triage
	// Slack is nil when the file has no slack block, or an invalid one.
	Slack *Slack
	// SlackErr is why the file's slack block is invalid, or nil. It does not
	// fail the load: the operator runs as without the block, and only the
	// Slack process refuses to start with it.
	SlackErr error
}

// Triage switches on the built-in reads of the target workload (pods,
// rollout history, autoscaler, the operator's own incidents) and with them
// the pods.*, rollout.* and hpa.* reads of a catalogue. Logs is nil unless
// triage.logs.enabled is true.
type Triage struct {
	Logs *TriageLogs
}

// TriageLogs lets triage read the tail of container logs of a workload that
// shows trouble.
type TriageLogs struct {
	// TailLines is how many lines are read per container.
	TailLines int
}

// Limits of triage.logs.tailLines.
const (
	DefaultLogTailLines = 200
	MinLogTailLines     = 10
	MaxLogTailLines     = 1000
)

// Agent turns the assessment into several rounds of reads, chosen by the
// model, before it explains. It is nil unless advisor.agent.enabled is true.
type Agent struct {
	// MaxRounds is how often the model is asked which reads to make.
	MaxRounds int
	// MaxReads is how many reads the model may choose in total.
	MaxReads int
	// Logs also shows the model the log excerpts triage stored. It needs
	// triage.logs.enabled.
	Logs bool
	// Reasoning is sent as reasoning_effort with every agent call when set.
	Reasoning string
}

// Agent defaults and limits.
const (
	DefaultAgentRounds = 3
	MaxAgentRounds     = 6
	DefaultAgentReads  = 6
	MaxAgentReads      = 12
)

// Slack is where incident messages are delivered. The operator never opens
// TokenFile; only the Slack process reads it.
type Slack struct {
	Channel   string
	TokenFile string
	APIURL    string
}

// Slack defaults and limits.
const (
	DefaultSlackAPIURL = "https://slack.com/api"
	// SlackTokenDir is the only directory a Slack token file may lie in.
	SlackTokenDir = "/etc/olorin/slack/"
)

// slackChannel is a public or private channel ID, never a name.
var slackChannel = regexp.MustCompile(`^[CG][A-Z0-9]{8,}$`)

// Advisor is the language model that chooses further reads and explains an
// investigation. URL is the base of an OpenAI-compatible API; TokenFile is
// optional. Budget bounds a whole assessment. A Reasoning level is sent as
// reasoning_effort only when set.
type Advisor struct {
	URL       string
	Model     string
	TokenFile string
	Budget    time.Duration
	Reasoning struct{ Reads, Hypotheses string }
	// CAFile is an optional PEM bundle of certificate authorities the
	// model server's certificate may be signed by, in addition to the
	// system's.
	CAFile string
	// Agent is nil unless advisor.agent.enabled is true.
	Agent *Agent
}

// Advisor budget limits.
const (
	DefaultAdvisorBudget = 90 * time.Second
	MinAdvisorBudget     = 10 * time.Second
	MaxAdvisorBudget     = 300 * time.Second
)

// reasoningLevel is what a reasoning value may be made of: a word such as
// low, medium or high.
var reasoningLevel = regexp.MustCompile(`^[a-z]+$`)

// Prometheus is where the operator queries metrics. TokenFile is optional.
// CAFile is an optional PEM bundle of certificate authorities the server's
// certificate may be signed by, in addition to the system's. prom.Source,
// which it is meant for, keeps the client it builds from the bundle: a
// bundle replaced later takes effect only when the operator is restarted.
type Prometheus struct {
	URL       string `yaml:"url"`
	TokenFile string `yaml:"tokenFile"`
	CAFile    string `yaml:"caFile"`
}

// Service is one workload a source may raise incidents for. Namespace and
// Deployment are substituted into queries and used to read the workload, so
// both are DNS labels; Deployment defaults to Name.
type Service struct {
	Name       string `yaml:"name"`
	Namespace  string `yaml:"namespace"`
	Deployment string `yaml:"deployment"`
}

// Source types. The type is also the path segment the source is served under:
// /v1/webhooks/<type>/<name>.
const (
	TypeGrafana      = "grafana"
	TypeAlertmanager = "alertmanager"
)

// Source is one webhook sender. Cluster and Environment are the identity every
// incident from it carries; they never come from the alert.
type Source struct {
	Name         string    `yaml:"name"`
	Type         string    `yaml:"type"`
	TokenFile    string    `yaml:"tokenFile"`
	Cluster      string    `yaml:"cluster"`
	Environment  string    `yaml:"environment"`
	ServiceLabel string    `yaml:"serviceLabel"`
	Services     []Service `yaml:"services"`
	StoredLabels []string  `yaml:"storedLabels"`
}

// file is the on-disk shape; retention is a string so a bad value is reported
// by field name.
type file struct {
	Retention        string        `yaml:"retention"`
	MaxOpenIncidents int           `yaml:"maxOpenIncidents"`
	Sources          []Source      `yaml:"sources"`
	Evidence         *evidenceFile `yaml:"evidence"`
	Advisor          *advisorFile  `yaml:"advisor"`
	Triage           *triageFile   `yaml:"triage"`
	// Slack is decoded on its own (see slackBlock), so that nothing wrong
	// inside it fails the load of the file.
	Slack yaml.Node `yaml:"slack"`
}

// evidenceFile is the on-disk evidence block. The on-disk blocks are named
// types because the decoder names the type in its errors: an unknown key
// then reads "not found in type config.evidenceFile", not a struct literal.
type evidenceFile struct {
	Prometheus *Prometheus `yaml:"prometheus"`
}

// slackFile is the on-disk slack block. Its fields are strings.
type slackFile struct {
	Channel   string `yaml:"channel"`
	TokenFile string `yaml:"tokenFile"`
	APIURL    string `yaml:"apiURL"`
}

// advisorFile is the on-disk advisor block; budget is a string so a bad value
// is reported by field name.
type advisorFile struct {
	URL       string        `yaml:"url"`
	Model     string        `yaml:"model"`
	TokenFile string        `yaml:"tokenFile"`
	Budget    string        `yaml:"budget"`
	Reasoning reasoningFile `yaml:"reasoning"`
	CAFile    string        `yaml:"caFile"`
	Agent     *agentFile    `yaml:"agent"`
}

// reasoningFile is the on-disk advisor.reasoning block: the levels of the
// two-step assessment. The agent's level is advisor.agent.reasoning.
type reasoningFile struct {
	Reads      string `yaml:"reads"`
	Hypotheses string `yaml:"hypotheses"`
}

// agentFile is the on-disk advisor.agent block. The counts are pointers so
// that an explicit zero is rejected rather than read as "use the default".
type agentFile struct {
	Enabled   bool   `yaml:"enabled"`
	MaxRounds *int   `yaml:"maxRounds"`
	MaxReads  *int   `yaml:"maxReads"`
	Logs      bool   `yaml:"logs"`
	Reasoning string `yaml:"reasoning"`
}

// triageFile is the on-disk triage block.
type triageFile struct {
	Enabled bool            `yaml:"enabled"`
	Logs    *triageLogsFile `yaml:"logs"`
}

// triageLogsFile is the on-disk triage.logs block. The count is a pointer
// so that an explicit zero is rejected rather than read as "use the
// default".
type triageLogsFile struct {
	Enabled   bool `yaml:"enabled"`
	TailLines *int `yaml:"tailLines"`
}

// Load reads and validates the configuration at path. Every error names the
// file and, for invalid values, the field.
func Load(path string) (*Config, error) {
	var f file
	if err := yamlfile.Load(path, &f); err != nil {
		if hint := oldServicesForm(path); hint != nil {
			return nil, hint
		}
		return nil, err
	}
	cfg, err := f.validate()
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if cfg.SlackErr != nil {
		cfg.SlackErr = fmt.Errorf("%s: %w", path, cfg.SlackErr)
	}
	return cfg, nil
}

// oldServicesForm reports a services entry written as a plain string, the
// form before services became objects, so the error names the field instead
// of a YAML construction failure. It returns nil when there is no such entry.
func oldServicesForm(path string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var probe struct {
		Sources []struct {
			Services []yaml.Node `yaml:"services"`
		} `yaml:"sources"`
	}
	if yaml.Load(data, &probe) != nil {
		return nil
	}
	for i, src := range probe.Sources {
		for j, n := range src.Services {
			if n.Kind != yaml.MappingNode {
				return fmt.Errorf("%s: sources[%d].services[%d]: must be an object with name and namespace; "+
					"services is no longer a list of names (see the README configuration section)", path, i, j)
			}
		}
	}
	return nil
}

func (f *file) validate() (*Config, error) {
	retention, err := time.ParseDuration(f.Retention)
	if err != nil {
		return nil, fmt.Errorf("retention: %q is not a duration such as 168h", f.Retention)
	}
	if retention <= 0 {
		return nil, fmt.Errorf("retention: must be greater than zero, got %q", f.Retention)
	}
	if f.MaxOpenIncidents < 1 {
		return nil, fmt.Errorf("maxOpenIncidents: must be at least 1, got %d", f.MaxOpenIncidents)
	}
	if len(f.Sources) == 0 {
		return nil, fmt.Errorf("sources: at least one source is required")
	}
	seen := map[string]bool{}
	for i := range f.Sources {
		s := &f.Sources[i]
		if err := s.validate(i); err != nil {
			return nil, err
		}
		if seen[s.Name] {
			return nil, fmt.Errorf("sources[%d].name: duplicate source name %q", i, s.Name)
		}
		seen[s.Name] = true
	}
	cfg := &Config{Retention: retention, MaxOpenIncidents: f.MaxOpenIncidents, Sources: f.Sources}
	if f.Evidence != nil && f.Evidence.Prometheus != nil {
		if err := f.Evidence.Prometheus.validate(); err != nil {
			return nil, err
		}
		cfg.Prometheus = f.Evidence.Prometheus
	}
	if f.Triage != nil {
		t, err := f.Triage.validate()
		if err != nil {
			return nil, err
		}
		cfg.Triage = t
	}
	if f.Advisor != nil {
		a, err := f.Advisor.validate()
		if err != nil {
			return nil, err
		}
		if a.Agent != nil && a.Agent.Logs && (cfg.Triage == nil || cfg.Triage.Logs == nil) {
			return nil, fmt.Errorf("advisor.agent.logs: needs triage.logs.enabled: there are no log excerpts to show without it")
		}
		cfg.Advisor = a
	}
	if f.Slack.Kind != 0 && f.Slack.Tag != "!!null" {
		sf, err := slackBlock(&f.Slack)
		if err == nil {
			cfg.Slack, err = sf.validate()
		}
		cfg.SlackErr = err
	}
	return cfg, nil
}

func (p *Prometheus) validate() error {
	if err := CheckURL("evidence.prometheus.url", p.URL); err != nil {
		return err
	}
	return CheckCAFile("evidence.prometheus.caFile", p.CAFile)
}

// CheckCAFile accepts "" (the system's authorities only) or the absolute,
// clean path of a file: no ".", ".." or empty element, and no trailing
// slash, which would name a directory. The file is read when the first
// connection is made, not here. The error starts with field.
func CheckCAFile(field, p string) error {
	if p == "" {
		return nil
	}
	if !path.IsAbs(p) || path.Clean(p) != p || strings.HasSuffix(p, "/") {
		return fmt.Errorf("%s: %q must be the absolute path of a file, without ., .. or empty elements and without a trailing slash", field, p)
	}
	return nil
}

// validate returns nil for a block that is not enabled: nothing in a
// disabled block is used, but its values are still checked.
func (f *triageFile) validate() (*Triage, error) {
	t := &Triage{}
	if l := f.Logs; l != nil {
		lines := DefaultLogTailLines
		if l.TailLines != nil {
			lines = *l.TailLines
		}
		if lines < MinLogTailLines || lines > MaxLogTailLines {
			return nil, fmt.Errorf("triage.logs.tailLines: %d is outside %d to %d", lines, MinLogTailLines, MaxLogTailLines)
		}
		if l.Enabled {
			if !f.Enabled {
				return nil, fmt.Errorf("triage.logs.enabled: needs triage.enabled")
			}
			t.Logs = &TriageLogs{TailLines: lines}
		}
	}
	if !f.Enabled {
		return nil, nil
	}
	return t, nil
}

// validate returns nil for a block that is not enabled; its values are
// still checked.
func (f *agentFile) validate() (*Agent, error) {
	a := &Agent{MaxRounds: DefaultAgentRounds, MaxReads: DefaultAgentReads, Logs: f.Logs, Reasoning: f.Reasoning}
	if f.MaxRounds != nil {
		a.MaxRounds = *f.MaxRounds
	}
	if f.MaxReads != nil {
		a.MaxReads = *f.MaxReads
	}
	if a.MaxRounds < 1 || a.MaxRounds > MaxAgentRounds {
		return nil, fmt.Errorf("advisor.agent.maxRounds: %d is outside 1 to %d", a.MaxRounds, MaxAgentRounds)
	}
	if a.MaxReads < 1 || a.MaxReads > MaxAgentReads {
		return nil, fmt.Errorf("advisor.agent.maxReads: %d is outside 1 to %d", a.MaxReads, MaxAgentReads)
	}
	if err := CheckReasoning("advisor.agent.reasoning", f.Reasoning); err != nil {
		return nil, err
	}
	if !f.Enabled {
		return nil, nil
	}
	return a, nil
}

// CheckURL accepts an http or https URL with a host and no user info, query
// string or fragment. The error starts with field.
func CheckURL(field, raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("%s: %q is not a URL: %w", field, raw, err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("%s: %q must start with http:// or https://", field, raw)
	}
	if u.Hostname() == "" {
		return fmt.Errorf("%s: %q has no host", field, raw)
	}
	if u.User != nil {
		return fmt.Errorf("%s: must not contain user info; use tokenFile for credentials", field)
	}
	if u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return fmt.Errorf("%s: must not contain a query string or fragment", field)
	}
	return nil
}

func (f *advisorFile) validate() (*Advisor, error) {
	if err := CheckURL("advisor.url", f.URL); err != nil {
		return nil, err
	}
	if f.Model == "" {
		return nil, fmt.Errorf("advisor.model: must not be empty")
	}
	a := &Advisor{URL: f.URL, Model: f.Model, TokenFile: f.TokenFile, Budget: DefaultAdvisorBudget}
	if f.Budget != "" {
		d, err := time.ParseDuration(f.Budget)
		if err != nil {
			return nil, fmt.Errorf("advisor.budget: %q is not a duration such as 90s", f.Budget)
		}
		if d < MinAdvisorBudget || d > MaxAdvisorBudget {
			return nil, fmt.Errorf("advisor.budget: %s is outside %s to %s", d, MinAdvisorBudget, MaxAdvisorBudget)
		}
		a.Budget = d
	}
	if err := CheckReasoning("advisor.reasoning.reads", f.Reasoning.Reads); err != nil {
		return nil, err
	}
	if err := CheckReasoning("advisor.reasoning.hypotheses", f.Reasoning.Hypotheses); err != nil {
		return nil, err
	}
	a.Reasoning.Reads, a.Reasoning.Hypotheses = f.Reasoning.Reads, f.Reasoning.Hypotheses
	if err := CheckCAFile("advisor.caFile", f.CAFile); err != nil {
		return nil, err
	}
	a.CAFile = f.CAFile
	if f.Agent != nil {
		agent, err := f.Agent.validate()
		if err != nil {
			return nil, err
		}
		a.Agent = agent
	}
	return a, nil
}

// slackBlock decodes the slack block strictly: a mapping of known keys,
// each given once, with string values. The error names the key and its
// line.
func slackBlock(n *yaml.Node) (*slackFile, error) {
	if n.Kind != yaml.MappingNode {
		return nil, fmt.Errorf("slack: line %d: must be a mapping with channel, tokenFile and apiURL", n.Line)
	}
	sf := &slackFile{}
	fields := map[string]*string{"channel": &sf.Channel, "tokenFile": &sf.TokenFile, "apiURL": &sf.APIURL}
	seen := map[string]int{} // key → line
	for i := 0; i+1 < len(n.Content); i += 2 {
		k, v := n.Content[i], n.Content[i+1]
		field, known := fields[k.Value]
		if !known || k.Kind != yaml.ScalarNode {
			return nil, fmt.Errorf("slack.%s: line %d: unknown key; the keys are channel, tokenFile and apiURL", k.Value, k.Line)
		}
		if first, dup := seen[k.Value]; dup {
			return nil, fmt.Errorf("slack.%s: lines %d and %d: key given twice", k.Value, first, k.Line)
		}
		seen[k.Value] = k.Line
		if v.Kind != yaml.ScalarNode || (v.Tag != "!!str" && v.Tag != "!!null") {
			return nil, fmt.Errorf("slack.%s: line %d: must be a string", k.Value, v.Line)
		}
		if v.Tag == "!!str" {
			*field = v.Value
		}
	}
	return sf, nil
}

func (f *slackFile) validate() (*Slack, error) {
	if !slackChannel.MatchString(f.Channel) {
		return nil, fmt.Errorf("slack.channel: %q must be a channel ID matching %s, not a channel name", f.Channel, slackChannel)
	}
	clean := path.Clean(f.TokenFile)
	if f.TokenFile == "" || !path.IsAbs(clean) || !strings.HasPrefix(clean, SlackTokenDir) {
		return nil, fmt.Errorf("slack.tokenFile: %q must be a file under %s", f.TokenFile, SlackTokenDir)
	}
	sl := &Slack{Channel: f.Channel, TokenFile: clean, APIURL: f.APIURL}
	if sl.APIURL == "" {
		sl.APIURL = DefaultSlackAPIURL
	}
	if err := CheckURL("slack.apiURL", sl.APIURL); err != nil {
		return nil, err
	}
	return sl, nil
}

// CheckReasoning accepts "" (not sent) or a reasoning_effort level made of
// lower-case letters, such as low or medium. The error starts with field.
func CheckReasoning(field, v string) error {
	if v != "" && !reasoningLevel.MatchString(v) {
		return fmt.Errorf("%s: %q must be lower-case letters only, such as low or medium", field, v)
	}
	return nil
}

func (s *Source) validate(i int) error {
	if errs := validation.IsDNS1123Label(s.Name); len(errs) > 0 {
		return fmt.Errorf("sources[%d].name: %q is not a DNS label: %s", i, s.Name, errs[0])
	}
	if s.Type != TypeGrafana && s.Type != TypeAlertmanager {
		return fmt.Errorf("sources[%d].type: %q is not supported, must be %s or %s", i, s.Type, TypeGrafana, TypeAlertmanager)
	}
	for _, req := range []struct{ field, value string }{
		{"tokenFile", s.TokenFile},
		{"cluster", s.Cluster},
		{"environment", s.Environment},
		{"serviceLabel", s.ServiceLabel},
	} {
		if req.value == "" {
			return fmt.Errorf("sources[%d].%s: must not be empty", i, req.field)
		}
	}
	if len(s.Services) == 0 {
		return fmt.Errorf("sources[%d].services: at least one service is required", i)
	}
	seen := map[string]bool{}
	for j := range s.Services {
		svc := &s.Services[j]
		if err := svc.validate(); err != nil {
			return fmt.Errorf("sources[%d].services[%d].%w", i, j, err)
		}
		if seen[svc.Name] {
			return fmt.Errorf("sources[%d].services[%d].name: duplicate service name %q", i, j, svc.Name)
		}
		seen[svc.Name] = true
	}
	if len(s.StoredLabels) > maxStoredLabels {
		return fmt.Errorf("sources[%d].storedLabels: %d entries, at most %d allowed", i, len(s.StoredLabels), maxStoredLabels)
	}
	return nil
}

// validate checks the service and defaults Deployment to Name. The error
// starts with the field name.
func (v *Service) validate() error {
	if !serviceName.MatchString(v.Name) {
		return fmt.Errorf("name: %q must match %s", v.Name, serviceName)
	}
	if v.Namespace == "" {
		return fmt.Errorf("namespace: must not be empty")
	}
	if errs := validation.IsDNS1123Label(v.Namespace); len(errs) > 0 {
		return fmt.Errorf("namespace: %q is not a DNS label: %s", v.Namespace, errs[0])
	}
	if v.Deployment == "" {
		v.Deployment = v.Name
	}
	if errs := validation.IsDNS1123Label(v.Deployment); len(errs) > 0 {
		return fmt.Errorf("deployment: %q is not a DNS label: %s (set deployment explicitly)", v.Deployment, errs[0])
	}
	return nil
}

// Source returns the configured source with the given name.
func (c *Config) Source(name string) (*Source, bool) {
	for i := range c.Sources {
		if c.Sources[i].Name == name {
			return &c.Sources[i], true
		}
	}
	return nil, false
}

// AllowsService reports whether the source accepts alerts for service.
func (s *Source) AllowsService(service string) bool {
	_, ok := s.Service(service)
	return ok
}

// Service returns the configured service with the given name; Deployment is
// already defaulted.
func (s *Source) Service(name string) (Service, bool) {
	for _, svc := range s.Services {
		if svc.Name == name {
			return svc, true
		}
	}
	return Service{}, false
}
