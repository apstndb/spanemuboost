.PHONY: test lint emulator-smoke omni-smoke image-discovery-test

# Keep this as an explicit test-name list rather than a compact grouped regex so
# CI selection stays easy to audit when smoke coverage changes. Match either the
# top-level test name or one of its subtests.
EMULATOR_SMOKE_TEST_PATTERN = ^(TestProfileEmulator|TestDatabaseFixture|TestRunEmulatorWithClients|TestSetupEmulatorAndSetupClients|TestRuntimePlatformWithStartedRuntime|TestLazyRuntimeEmulatorWithSetupClients)($$|/)
OMNI_SMOKE_TEST_PATTERN = ^(TestProfileOmni|TestDatabaseFixtureOmni|TestRunOmniLatestLTS|TestRunOmniLegacyImages|TestRunOmni|TestRunOmniWithClients|TestOpenOmniClients|TestOpenOmniClientsReuseDefaultDatabase|TestOpenOmniClientsAllowDatabaseOverride|TestSetupClientsWithOmni|TestLazyRuntimeWithOmni|TestOpenOmniClientsRollsBackCreatedDatabaseOnFailure)($$|/)

test:
	go test -v ./...
lint:
	golangci-lint run
emulator-smoke:
	go test -v -race -count=1 -shuffle=on -p=1 -parallel=1 -run '$(EMULATOR_SMOKE_TEST_PATTERN)' ./...
# The serialized Omni matrix can approach Go's default ten-minute test timeout.
omni-smoke:
	SPANEMUBOOST_ENABLE_OMNI_TESTS=1 go test -v -timeout=15m -race -count=1 -shuffle=on -p=1 -parallel=1 -run '$(OMNI_SMOKE_TEST_PATTERN)' ./...

image-discovery-test:
	mise run images:test
