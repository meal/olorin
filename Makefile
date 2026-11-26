.PHONY: test replay

test:
	go test ./...

# Replays the public demo scenarios and prints both briefs. Uses no network at
# run time; the first build downloads one Go module (go.yaml.in/yaml/v4).
replay:
	@go run ./cmd/replay
