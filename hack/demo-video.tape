# Terminal recording of the demo, rendered by hack/demo-video.sh (run it
# through `make demo-video`). The script replaces @A@ and @B@ with the names
# of the Incidents of scenario A and B and runs vhs in an empty directory,
# with a kubeconfig of the demo's kind cluster whose default namespace is the
# operator's. Every command below is real and runs against that cluster.

Output demo.gif

Require kubectl
Require fold

Set Shell "bash"
Set FontSize 15
Set Width 1180
Set Height 340
Set Padding 20
Set Framerate 10
Set TypingSpeed 22ms
Set CursorBlink false
Set Theme "GitHub Dark"

Hide
Type "export PS1='$ ' && clear" Enter
Sleep 500ms
Show

Type "# One alert fired four times, each time with the system in a different state." Enter
Sleep 600ms
Type "kubectl get incidents" Enter
Sleep 6s

Type "# Olorin investigated each episode once. Save the briefs of the first two:" Enter
Sleep 600ms
Type "kubectl exec deploy/olorin -- /olorin brief @A@ > a.txt" Enter
Sleep 2500ms
Type "kubectl exec deploy/olorin -- /olorin brief @B@ > b.txt" Enter
Sleep 2500ms

Ctrl+L
Type "# Same alert, different next step. The playbook decides it from measurements:" Enter
Sleep 600ms
Type "grep -h '^Next step' a.txt b.txt | fold -s -w 108" Enter
Sleep 9s

Ctrl+L
Type "# Every number in a brief points to the evidence record it came from:" Enter
Sleep 600ms
Type "grep -A9 '^Facts' b.txt | fold -s -w 108" Enter
Sleep 10s

Ctrl+L
Type "# Optional: a model you run adds hypotheses. They must cite measured evidence," Enter
Type "# carry no numbers of their own, and never change the next step:" Enter
Sleep 600ms
Type "grep -A2 '^Model assessment' b.txt | fold -s -w 108" Enter
Sleep 13s

Ctrl+L
Type "# Nothing is executed: a proposed change is only a line in a brief." Enter
Type "# Run all of this yourself in a throw-away kind cluster:  make demo-e2e" Enter
Sleep 5s
