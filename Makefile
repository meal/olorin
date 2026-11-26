.PHONY: test replay

test:
	go test ./...

# Replays the public demo scenarios offline and prints both briefs.
replay:
	@go run ./cmd/replay
