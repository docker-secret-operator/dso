#!/bin/sh
# Mandatory synthetic security qualification (Linux). Runs the release-build security tests (no test bypass
# tags) in the isolated runner as namespace-local root, and the real-agent harness. It FAILS when the namespace
# cannot be created and when any required test did not actually pass, including by being skipped or renamed.
# It is not real Docker, real provider or privileged host qualification.
set -eu
cd "$(dirname "$0")/.."
runner=scripts/isotest.sh
out=$(mktemp -d)
trap 'rm -rf "$out"' EXIT

if ! ISO_ROOT=1 "$runner" true; then
	echo "QUALIFICATION FAILED: cannot create an isolated user, mount and network namespace." >&2
	echo "The runner needs unprivileged user namespaces (on Ubuntu 24.04+: sysctl kernel.apparmor_restrict_unprivileged_userns=0), unshare, setpriv, ip and chroot." >&2
	exit 1
fi

required='
internal/audit TestActivate_KeepsHistoryActivatesOnceAndAuthorizes
internal/audit TestActivate_RefusalsChangeNothing
internal/audit TestActivate_PersistenceFailuresNeedExplicitReconciliation
internal/audit TestActivate_DowngradeIsRefused
internal/audit TestActivate_ConcurrentAttemptsRecordOneActivation
internal/cli TestSecretEnforced_ReleaseActivationAndAuthorizedVaultCommands
internal/cli TestSecretEnforced_ReleaseMediatedInject
internal/cli TestSecretEnforced_ReleaseMediatedInjectRefusals
internal/cli TestSecretEnforced_ReleaseMediatedMigrate
internal/cli TestSecretEnforced_ReleaseMediatedUpResolutionAndDelivery
internal/cli TestSecretEnforced_ReleaseMediatedUpEndToEnd
internal/cli TestSecretEnforced_ReleaseMediatedUpFailures
internal/cli TestSecretEnforced_ReleaseMediatedUpRestrictedAgent
internal/cli TestSecretEnforced_NoStandaloneFallback
internal/cli TestSecretEnforced_ReleaseCentralThroughTheAgent
internal/cli TestSecretEnforced_ReleaseCentralMediationRefusals
internal/cli TestSecretEnforced_ReleaseCentralStandalone
internal/cli TestRunMigrate_Confirm_PerformsMigration
internal/cli TestRunMigrate_RealHomeDirectoryNeverTouched
internal/cli TestMigrateValidateIntegration_ValidMigration_Passes
internal/cli TestSecretEnforced_CentralAuthorityNeedsAnInitializedLedger
internal/agent TestCentralRPC_NeedsPrivilegeAndANonRestrictedMode
test/harness TestRealAgents_SecondAgentOnTheSameStateDirRefusesBeforeAnySideEffect
test/harness TestRealAgentBootAndSelfKillWithoutDocker
test/harness TestRealAgents_RefuseUntrustedAuditState
internal/agent TestInterruptBoundary_AcquisitionIsNotInterruptibleBeforeRegistration
internal/agent TestInterruptBoundary_OneOperationsCancellationNeverReachesAnother
internal/agent TestInterruptRestricted_ThroughTheIPCBoundary
internal/agent TestInterruptRestricted_UnprivilegedPeerIsRefused
internal/agent TestInterruptShutdown_WaitingRequestEndsAndNothingIsLeaked
internal/agent TestInterruptShutdown_ProducerAccountingAndNoCleanClassification
internal/agent TestInterruptAudit_ReportComesFromARegisteredProducer
internal/agent TestAwaitInitialDeliveries_EveryExpectedContainer
internal/agent TestAwaitInitialDeliveries_WaitsForTheLastReplica
internal/agent TestDeliveryScope_NeverExpands
internal/centralsvc TestValueOpen_NeverMigratesOrAdopts
'

# Tests that need the disposable synthetic writer or the test-only secret seam (never part of a release build).
required_tagged='
internal/cli TestCentralValueCommands_NeverMigrateAnOlderStore
internal/cli TestCentralValueCommands_NeverAdoptAnUnboundStoreWithProjects
internal/agent TestSecretEnforced_FileInjectionWithoutAuthorizationTouchesNothing
internal/centralsvc TestSecretEnforced_EveryCentralMutationNeedsAuthorizationFirst
internal/centralsvc TestSecretEnforced_CentralMutationsAreRecordedWithTheirScope
internal/centralsvc TestSecretEnforced_CentralMutationStoreFailureIsUnknown
internal/centralsvc TestSecretEnforced_CentralRefusedWriterTouchesNothing
internal/cli TestSecretEnforced_CentralLifecycleNeedsAuthorization
internal/cli TestCentralLifecycle_OrdinaryCommandsNeverMigrateOrAdopt
internal/cli TestCentralLifecycle_BackupOfAnOlderStoreDoesNotChangeIt
internal/cli TestCentralLifecycle_ExplicitMigrateThenAdopt
internal/cli TestCentralLifecycle_RestoreOverAnUnrelatedStoreIsRefused
internal/cli TestCentralLifecycle_OfflineOnlyBesideAnAgentSocket
internal/cli TestExpectedReplicas
internal/agent TestInterruptAuditFailure_StillProtectsAndAccountsLoss
internal/agent TestCentralRPC_UncertainRollbackIsUnknownAndNeverRetried
internal/agent TestCentralRPC_RollbackAuthorizedBeforeAcquisitionOrMutation
internal/agent TestCentralRPC_RequestsNeverMigrateOrAdoptStorage
internal/server TestInterruptActive_RollingHealthVerification
internal/server TestInterruptActive_RestartHealthWaitIsNotClaimedStopped
'

status=0
# run_set <tags> <list>: every listed test must run and pass; a skip, a failure or a missing test fails the target.
run_set() {
	tags=$1
	list=$2
	targs=""
	[ -n "$tags" ] && targs="-tags $tags"
	for pkg in $(printf '%s' "$list" | awk 'NF{print $1}' | sort -u); do
		pattern=$(printf '%s' "$list" | awk -v p="$pkg" '$1==p{printf "%s%s", sep, $2; sep="|"}')
		# shellcheck disable=SC2086
		ISO_ROOT=1 "$runner" go test -count=1 -v -timeout 15m $targs -run "^($pattern)\$" "./$pkg" >"$out/log" 2>&1 || {
			status=1
			echo "FAILED: ./$pkg ($tags)" >&2
			grep -E -- '--- FAIL|_test.go:[0-9]+:|^FAIL' "$out/log" | head -50 >&2
		}
		for name in $(printf '%s' "$list" | awk -v p="$pkg" '$1==p{print $2}'); do
			if ! grep -q -- "^--- PASS: $name " "$out/log"; then
				echo "REQUIRED TEST DID NOT PASS (failed, skipped or missing): $pkg $name" >&2
				status=1
			fi
		done
		if grep -q -- '--- SKIP' "$out/log"; then
			echo "A mandatory test or subtest was skipped in ./$pkg:" >&2
			grep -- '--- SKIP' "$out/log" >&2
			status=1
		fi
	done
}
run_set "" "$required"
run_set "dsotest,dsosynthetic" "$required_tagged"
total=$(( $(printf '%s' "$required" | grep -c .) + $(printf '%s' "$required_tagged" | grep -c .) ))
[ "$status" = 0 ] && echo "synthetic security qualification passed: $total required tests executed"
exit "$status"
