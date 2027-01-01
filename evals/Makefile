# Offline chat evals. From the repository root: make -C evals <target>
.PHONY: test suites

# Play every suite and transcript. No network, model or kei-proxy needed.
test:
	cd .. && go test -race ./evals/... && go test -race -run '^TestTranscripts$$' ./twitch

# Rewrite the generated parts: tool definitions and the system prompt.
suites:
	go test . -run '^TestSuites_generatedPartsAreCurrent$$' -update
