# Thin wrapper around the cross-platform Go CI driver (tools/ci).
# On Windows without make, run `go run ./tools/ci <target>` directly.
GO ?= go
CI := $(GO) run ./tools/ci

.PHONY: all fmt fmt-fix tidy vet lint test cover fuzz integration vuln secrets build cross docker schema help
all fmt fmt-fix tidy vet lint test cover fuzz integration vuln secrets build cross docker schema help:
	@$(CI) $@
