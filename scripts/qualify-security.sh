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
internal/audit TestIntegrityMarker_FormatThreeAndRestrictedOnEveryOpen
internal/audit TestIntegrityEvidenceFileAloneRestricts
internal/audit TestIntegrityMarkerCodecIsStrict
internal/audit TestIntegrityRestrictionCoversLoginButNotProtectiveRecords
internal/audit/integrity TestStateTamperingIsAViolation
test/harness TestRealIntegrity_ActivateOperateViolateAndRestart
internal/audit/evidence TestS3_ConditionalCreateAndHistory
internal/audit/evidence TestS3_EveryVersionAndDeleteMarkerShows
internal/audit/evidence TestS3_OutcomeClassification
internal/audit/evidence TestS3_CheckReportsMissingCapabilities
internal/audit/evidence TestS3_ConfigurationRefusals
internal/audit TestIntegrityGate_EachRestrictionRefusesAlone
internal/audit/integrity TestPublication_SignerReturningAnotherKeyIsNotUsed
internal/audit/integrity TestPublication_LiveConflictIsAViolation
internal/audit/integrity TestEnforcement_RestrictedUntilAnchoredThenEligible
internal/audit/integrity TestEnforcement_GrantIssuedBeforeRestrictionCannotBeUsed
internal/audit/integrity TestEnforcement_StaleAndUnanchoredLimits
internal/audit/integrity TestContinuity_RestartAndClockRollbackDoNotRefillTheAllowance
internal/audit/integrity TestContinuity_StrictNeedsRemoteVerificationAtStart
internal/audit/integrity TestContinuity_MissingOrDamagedStateIsNotRecreated
internal/audit/integrity TestInitializeNeverReplacesTrust
internal/audit/integrity TestPublication_UnknownOutcomeIsReconciledWithTheSameBytes
internal/audit/integrity TestPublication_CrashAfterAcceptanceIsRecovered
internal/audit/integrity TestPublication_ConflictAndStoreTamperingAreViolations
internal/audit/integrity TestPublication_SigningFailureAndWrongKey
internal/audit/integrity TestPublication_StatePersistFailureNeverReportsSuccess
internal/audit/integrity TestPublication_IdleDoesNotGrowTheHistory
internal/audit/integrity TestRotation_TrustMovesOnlyThroughTheOldKeyAndSurvivesInterruption
internal/audit/integrity TestRotation_UnavailableOldKeyCannotBeReplaced
internal/audit/integrity TestIndependentVerifier
internal/audit/integrity TestRollbackOfAllLocalStateIsDetectedByExternalEvidence
internal/audit/integrity TestDurableTip_BrokenOrClosedWriterOffersNothing
internal/audit/integrity TestRewrittenLedgerIsNeverSignedAsContinuation
internal/audit/integrity TestRotation_KeyWithoutSigningCapabilityIsRefused
internal/audit/integrity TestIndependentVerifier_ReuploadDoesNotRefreshEvidence
internal/audit/integrity TestPublisherRunStopsWithItsContext
internal/audit/integrity TestLimitsAreBounded
internal/cli TestAttachIntegrityRetriesAfterAStartupFailure
internal/cli TestIntegrityVerifyFromASuppliedCheckpoint
internal/audit/checkpoint TestGoldenVector
internal/audit/checkpoint TestEveryFieldIsAuthenticated
internal/audit/checkpoint TestParseAcceptsOnlyTheCanonicalForm
internal/audit/checkpoint TestVerify
internal/audit/checkpoint TestKeyRotationNeedsBothTheStatementAndTrust
internal/audit/checkpoint TestSignerIsRedacted
internal/audit/checkpoint TestKeyLifecycle
internal/audit/checkpoint TestKeyDirectorySyncFailureIsNotSuccess
internal/audit TestOpenRefusesGroupWritableParentWithGuidance
internal/audit TestCreationUnderUmask0002_AuditState
pkg/vault TestVaultOperationsRefuseGroupWritableDirectory
pkg/vault TestCreationUnderUmask0002_Vault
internal/agent TestSocketDirectoryMustBeSafe
internal/agent TestCreationUnderUmask0002_SocketDirectory
internal/store/sqlite TestOpenRefusesUnsafeCompanionAndLock
internal/store/sqlite TestCreationUnderUmask0002_CentralStore
internal/securefs TestOpenDir_DotDotInLinkTargetFollowsTheKernel
internal/audit TestH2C_MarkerPersistFailureFailsClosedAndIsNeverRecorded
internal/audit TestH2C_EvidenceFailureAtAnyStepPreventsTruncation
internal/audit TestR2_ActivePublicationFailureLeavesNoEligibleWriter
internal/audit TestR2_CleanPublicationFailureAtEveryStepLeavesRecoverableState
pkg/vault TestSet_FileSyncFailure_IsReportedAndNothingCommitted
pkg/vault TestSet_DirectorySyncFailure_IsReported
internal/securefs TestNoDescriptorLeak
internal/audit TestRefusedAuditOpensDoNotLeakDescriptors
internal/store/sqlite TestCentralStoreRefusalsDoNotLeakDescriptors
internal/store/sqlite TestCentralLockReplacedWhileWaitingIsRefused
internal/store/sqlite TestBackup_UnsafeDestinationsAreRefusedAndUntouched
internal/store/sqlite TestBackup_FileSyncFailureLeavesNoBackup
internal/store/sqlite TestBackup_DirectorySyncFailureIsSurfacedNotSwallowed
internal/store/sqlite TestMigrationBackup_SyncFailuresStopTheMigration
internal/store/sqlite TestSidecarsCreatedBySQLiteArePrivate
internal/centralsvc TestReplaceDatabase_RenameFailureKeepsThePreviousFile
internal/centralsvc TestReplaceDatabase_DirectorySyncFailureIsUnconfirmedNotSuccess
internal/centralsvc TestReplaceDatabase_DestinationCannotRedirectTheWrite
internal/centralsvc TestReplaceDatabase_LinkedCandidateIsRefused
internal/crypto TestKeyInstall_DirectorySyncFailureIsNotSuccess
internal/agent TestPersist_FileSyncFailureKeepsThePreviousJournal
internal/agent TestPersist_DirectorySyncFailureAfterRenameIsNotAFailedCommit
pkg/provider TestPrepareVerifiedLaunch_TamperAfterVerifyDoesNotAffectExecutedBytes
pkg/provider TestPrepareVerifiedLaunch_RejectsWritableBinary
pkg/provider TestPrepareVerifiedLaunch_RejectsWritableAncestor
pkg/provider TestPrepareLaunch_SkipVerifyStillRequiresTrustedLocation
internal/securefs TestWrongOwnerIsRefused
internal/securefs TestDir_ParentSubstitutionDoesNotRedirect
internal/securefs TestDir_RefusesLinkLeafAndBadNames
internal/securefs TestDir_UnsafeFileModeIsRefusedNotRepaired
internal/securefs TestOpenDir_RefusesWritableParent
internal/audit TestLedgerReplacedWhileOpenIsFenced
internal/audit TestH1A_FencesWhenLockReplacedAndDocumentsSecondWriterLimit
internal/audit TestH2C_ReplacedLedgerIsNeverAdopted
pkg/vault TestMasterKeyFile_UnsafeIsRefusedNotRepaired
pkg/config TestCheckDaemonTrust
internal/store/sqlite TestCompanionsAndReplacementAreRefused
internal/agent TestRemoveLeftover_UnlinksLinksButKeepsDirectories
internal/agent TestRemoveOwnedSocket_OnlyRemovesSockets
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
