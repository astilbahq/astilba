.PHONY: check verify verify-host verify-build verify-git verify-canvas check-app verify-app verify-app-core verify-app-build verify-app-go-a verify-app-go-b verify-app-go-c verify-app-go-d-to-l verify-app-go-m-to-o verify-app-go-p verify-app-go-q-to-r verify-app-go-s-to-z verify-app-go-operations verify-app-go-automation verify-app-go-crosshost verify-app-go-preview verify-app-go-network verify-app-go-revoked-host verify-app-go-revoked-primary verify-app-go-managed-keys verify-app-go-account-checks verify-image verify-agent-host verify-agent-host-core verify-agent-host-crosshost verify-agent-host-recovery verify-agent-host-visual verify-agent-host-upgrade verify-agent-host-upgrade-faults verify-troubleshooting-soak verify-agent-colima check-ci check-hooks check-source-size check-inline-sql check-vulnerabilities report-pins check-lane-budget dev dev-wipe

APP_COORDINATION_TESTS = ^TestCrossHostCoordinatedPlacement$$
APP_PREVIEW_RECOVERY_TESTS = ^TestPreviewRemovalSurvivesCheckpointUnion$$
APP_OPERATIONS_TESTS = ^Test(Troubleshooting|ManagedNetwork|Maintenance)
# The automation and Git tests, among them the only ones against a real Gitea and a real OpenBao.
APP_AUTOMATION_TESTS = ^Test(Automation|Git|OpenBao)
APP_NETWORK_TESTS = ^(TestAgentCannotSpendNetworkGeneration|TestRevocationSurvivesSpentGeneration|TestReceiptClaimsStayWithinMargin|TestRecoveryRefusesGenerationsNeverIssued|TestRecoveryKeepsRestoredGenerationHistory|TestUnaccountedReceiptDoesNotConflictWithItsHostsExport|TestRestoredManagementRecoversAHostAhead|TestHostileClaimsAfterRestoreMoveNothing|TestUnfencedHostAheadRecoversThroughFencing|TestRefusedRemovalFallsBackToTheWholeManifest|TestReAddedMemberReceivesItsWholeManifest|TestSweepWaitsForAManifestOnItsWay|TestRevokedMemberHoldsTheNetworkOnlyThroughItsPeers|TestRevokedMemberReadsPendingWhileAnythingIs|TestRenewedMemberWaitsForItsHostUntilRevokedAgain|TestRemovedMemberHoldsTheNetworkUntilItAnswersOrIsRevoked|TestImportedRevokedMemberWaitsOnlyForTheRemainingHosts|TestRestoredRevokedMemberWaitsOnlyForTheRemainingHosts|TestRecoveryNeedsNothingFromARevokedServer|TestRecoveryRefusesAnotherMachinesExportForARevokedServer|TestRecoveryIgnoresARevokedServersExportedOutcome|TestRouteConflictHoldsAMemberOnlyForItsGeneration|TestRepeatedRouteConflictsHoldBackOnlyTheRefusingHost|TestRevocationReachesARefusingHostWithNoRecord|TestMisdescribingHostLimitsOnlyItsOwnRemoval|TestReplayedDescriptionDoesNotSpendTheNetworkGeneration|TestRemovingAMemberThatNeverJoinedReleasesTheNetwork|TestAcknowledgedRemovalCannotStandInForJoining|TestUnpreparedHostIsHeldUntilItReportsReady|TestMemberWithAnotherMembersKeyIsAskedAgainOnlyWhenTheNetworkChanges|TestLongOperationHistoryKeepsCrossHostDeploymentAndExport|TestRecoveryReadsABaseCapturedBeforeHistoryWasBounded|TestBusyWorkspaceStaysWithinTheArchiveLimits|TestCrossHostDeploymentShortensAWindowThatDoesNotSeal|TestRecoveredHistoryTravelsInLaterBases|TestFrequentCoordinatedBackupsShortenTheWindow|TestUnpreparedHoldDoesNotDependOnTheNote|TestMemberNotedByTheKeyMigrationIdentifiesAgain|TestReceiptlessNetworkFailureWaitsForTheWorkspaceLock|TestRecoveryReleasesNetworkSweepHolds)$$
APP_REVOKED_HOST_TESTS = ^(TestEnvironmentMovesOffARevokedSecondary|TestEnvironmentConsolidatesOffARevokedSecondary|TestRevocationReleasesAHeldDeployment|TestDeploymentFinishesWithoutAHostRevokedAfterPublication|TestRevokingAPrimaryReleasesItsSecondaries|TestRevocationEndsStandaloneWorkForGood|TestRevokedConsumerStopsABackupBeforeItStarts|TestRevokedPrimaryResumesItsConsumers|TestRevokedPrimaryEndsAnUpgradeWaitingForTheOwner|TestRevocationStopsAReleaseCommandThatHasNotStarted|TestRefreshShowsARevokedHostAsUnknown|TestBackupSurvivesLosingAConsumerAfterIt|TestRevocationDuringCheckpointClosesIt|TestRevokedPrimaryEndsACancelledUpgrade|TestPlanLeavingAServerBehindNeedsItStillRevoked|TestRevokedHostWithNothingLeftLosesItsRuntimeRecord|TestRecoveryKeepsWorkARevocationSettled|TestRevocationReleasesAHostHeldInPreparation|TestPublishedDeploymentSurvivesLosingItsPrimaryBeforeTheNextPass|TestRevokedConsumerStopsABackupNotYetSent)$$
# Replacing a revoked primary, and restoring what a lost server held.
APP_REVOKED_PRIMARY_TESTS = ^(TestReplacingARevokedPrimaryStartsItsVolumesEmpty|TestSecondaryTakesOverFromARevokedPrimary|TestReplacementCanBeRetriedOnTheSameServer|TestReplacementNeedsThePrimaryStillRevoked|TestReplacementPreparesTheNewPrimarysIngress|TestReplacementLeavesALoneIngressAlone|TestReplacementMovesOnWhenItsTargetIsRevokedToo|TestReplacementKeepsADeclaredVolumeNothingMounts|TestReplacementOntoAFormerSecondaryKeepsOneUnit|TestStaleReplacementDoesNotUndoANewerOne|TestRecoveryKeepsAReplacedPrimaryDetached|TestRecoveryContinuesWithoutARevokedSecondary|TestRecoveryIgnoresWhatARevokedParticipantClaims|TestRecoveryIgnoresWhatARevokedHostStillRuns|TestRecoveryRestoresARevokedPrimarysRootFromManagement|TestRecoveryExplainsALostRevokedPrimaryRoot|TestRecoveryUsesARevokedPrimarysCapsulesManagementLacks|TestRecoveryExtendsARevokedPrimarysRootOnlyAsManagementSealedIt|TestRecoveryFitsAParticipantsProofOfProgressBeyondTheBackup|TestRecoveryResumesAnInterruptedReplacement|TestRestoringALostServersSnapshotOnTheNewPrimary|TestRestoreReportsAreCheckedAgainstTheirCommand|TestRestoreIsReleasedOnlyWhileItsConditionsHold|TestRestoringNeedsRecentAuthentication|TestRestoreNeedsTheVolumeStillDeclared|TestRestoringOntoAnEnvironmentAcrossServers|TestRestoreAnAgentLostIsStoppedAfterItsDeadline|TestCuttingOverToARestoredVolume|TestDiscardingARestoredVolume|TestAnExposedDestinationNeedsAnAcknowledgement|TestARestoresServerKeepsItsDestinationExposed|TestACutoverAndADiscardExcludeEachOther|TestARestoresDiscardTravelsWithItsWorkspace|TestACoordinatedBackupWaitsForAnAgentThatKeepsItsPrefix|TestReplacementStartsADatabaseAsNewStorage|TestRecoveryHoldsARevokedPrimaryToTheCheckpointsManagementKept)$$
# Managed AWS keys: their installation, rotation, re-minting and revocation.
APP_MANAGED_KEY_TESTS = ^(TestAMintCutShortIsRevokedOnceItsDeadlinePasses|TestRevokingALiveServersKeyExposesNothing|TestFoundUsersShowTheirRevocationAndPeersAreLeftAlone|TestAReplacementCredentialMustBelongToTheSameAccount|TestABusyEnvironmentDoesntHoldUpRevocation|TestAKeyWhoseUserIsGoneIsRevokedWhateverIAMAnswers|TestAKeyWhoseUserMovedOffThePathStaysRevoking|TestUnlistedUsersWithoutAKeyAreRevokedOnceTheyWouldBeListed|TestAWorkspaceHoldingItsLockCantStopAnotherWorkspacesRevocation|TestManyDueKeysDelayAnotherWorkspacesRevocationByOneTurn|TestARevocationClaimReadsABoundedNumberOfRows|TestAKeyLatchedDuringARevocationClaimKeepsItsTurn|TestAHeldRevocationTurnHoldsUpOnlyItsOwnExpiredMints|TestAMintDeadlineNearTheLargestTimeIsRefused|TestASlowWorkspaceLeavesTheNextItsTimeToAskAWS|TestAnImportsKeysCantHoldUpAnotherWorkspacesRevocation|TestAKeyInstallClaimReadsABoundedNumberOfRows|TestAStaleInstallTurnDoesntHoldUpTheClaim|TestAKeyBroughtDueDuringAClaimKeepsItsTurn|TestARemintClaimReadsABoundedNumberOfRows|TestAHealthyDestinationWaitsForItsRotation|TestAnOpenRevocationDoesntHoldUpTheExpiredMintLatch|TestAHeldTurnHoldsUpOnlyItsOwnExpiredMints|TestAHeldUpRemintLookCostsOnlyItsWorkspacesTurn|TestTheExpiredMintLatchTakesTheOldestThousandAtATime|TestAnOwnerRotatesAKeyWithoutRevokingItsServer|TestKeysRotateOnTheirAccountsSchedule|TestAFailedRotationKeepsTheOldKeyAndRetries|TestARotationDoesntWaitForARetiredEnvironment|TestARotationFailureClearsOnceNoKeyIsNeeded|TestRevokingAServerClearsItsRotationFailure|TestARevocationDuringARotationLeavesNoFailure|TestASupersessionReadBeforeTheNewKeyWasLatchedKeepsTheOldKey|TestAMalformedPolicyDoesntStopOtherKeyInstalls|TestImportedKeyInstallsDontHoldUpAnotherWorkspacesInstall|TestAManagedKeyIsScopedAndRevokedWithItsServer|TestAHandedOverKeyLivesUntilTheOwnerRevokesIt|TestARenewedServerGetsANewKey|TestAHandedOverKeyMovesWithItsWorkspace|TestAFailedMintLeavesNothingBehind|TestTheAccountCheckReportsUsersManagementDidntMake|TestARestoreFromAManagedDestinationGetsItsOwnKey|TestManyEndedRecoveryKeysDontHoldUpAnotherWorkspacesLatch)$$
# Managed AWS account checks, the peer users they report, and owners asking for the sweep, check
# or a re-mint to run now.
APP_ACCOUNT_CHECK_TESTS = ^(TestUniqueJobsAskedForTogetherTakeTheirSlotsInOneOrder|TestOwnersAskingForTheCheckAndSweepAtOnceDontDeadlock|TestACheckThatFailsInManagementIsShownAndBacksOff|TestAnUnreportedClaimLapsesAfterItsLease|TestACheckOvertakenByANewerOneRecordsNothing|TestACheckAskedForAgainWhileItRunsStillReports|TestAReleasedClaimIsAskedForOrDueAgain|TestACheckRecordsAfterTheClockStepsBack|TestCheckNowNeedsRecentAuthentication|TestCheckRequestsAreMergedWithinTheCooldown|TestAWorkspaceAskingForChecksWaitsItsTurn|TestChecksAskedForAgainAndAgainDontHoldBackAnotherWorkspacesDueChecks|TestAKeyACheckDeletedIsReportedThoughTheCheckDoesnt|TestDeletionCountsSurviveOverlappingReports|TestAKeyIsCountedBeforeACheckDeletesIt|TestAKeyBeingDeletedIsReportedOnceConfirmedGone|TestAPreviousReleasesUnreportedClaimLapsesAfterItsLease|TestRevokingAServerAsksForItsJobsTogether|TestAClaimWithNothingDueReadsFewAccounts|TestAKeyOnAMovedUserIsReportedOnceTheUserIsDeleted|TestAKeyBeingDeletedIsReportedOnceItsUsersRevocationDeletesIt|TestAKeyBeingDeletedIsDeletedBeforeTheListing|TestAUserMadeAgainUnderARevokedNameIsReported|TestAUserMadeAgainUnderAnActiveKeysNameIsReported|TestARevokedUserStillListedIsComparedByItsID|TestAnExtraKeyOnARevokingKeysUserIsDeleted|TestARevocationReportsTheKeysItDeletes|TestAKeyWhoseUserGoesWhileACheckDeletesItIsReported|TestAUserMadeAgainSinceItsKeysWereListedIsNotTakenForManagements|TestAKeyReportedDeletedIsNotCountedAgain|TestAUserMadeAgainWithAPeersTagIsNotThePeers|TestAUserMadeAgainWithoutTheBoundaryShowsWhyItsRevocationFails|TestAPeerUserAlertsUntilItIsAcknowledgedByName|TestEachPeerUserHasItsOwnAlert|TestAnUnacknowledgedPeerUserCanBeRevoked|TestManyPeerUsersAlertOverSeveralSweeps|TestAFoundUserDeletedDuringTheCheckIsLeftOut|TestACheckAskedForAsTheAccountCheckEndsRuns|TestARevocationAskedForAsTheKeySweepEndsRuns|TestARetryAskedForWhileAReMintRunsMintsOnceItEnds|TestAKilledJobFreesItsSlotWithinMinutes)$$
APP_FAMILY_TESTS = $(APP_COORDINATION_TESTS)|$(APP_PREVIEW_RECOVERY_TESTS)|$(APP_OPERATIONS_TESTS)|$(APP_AUTOMATION_TESTS)|$(APP_NETWORK_TESTS)|$(APP_REVOKED_HOST_TESTS)|$(APP_REVOKED_PRIMARY_TESTS)|$(APP_MANAGED_KEY_TESTS)|$(APP_ACCOUNT_CHECK_TESTS)
# The name lanes split the tests no family selects by the letter after Test, and the
# last takes whatever the others leave. `make check-lane-budget` proposes these ranges
# from measured test times.
APP_A_TESTS = ^TestA
APP_B_TESTS = ^TestB
APP_C_TESTS = ^TestC
APP_D_TO_L_TESTS = ^Test[D-L]
APP_M_TO_O_TESTS = ^Test[M-O]
APP_P_TESTS = ^TestP
APP_Q_TO_R_TESTS = ^Test[Q-R]
NATIVE_GO = sudo --preserve-env=GOCACHE,GOMODCACHE,GITHUB_ACTIONS env PATH=/opt/astilba-plat4/go/bin:/opt/astilba-plat4/bin:/usr/sbin:/usr/bin:/sbin:/bin CGO_ENABLED=1
NATIVE_AGENT_GO = $(NATIVE_GO) PLAT_APP_DOCKER_HOST=unix:///run/astilba-plat4/docker.sock ASTILBA_NATIVE_AGENT=1 /opt/astilba-plat4/go/bin/go test -race -count=1 -v

check:
	$(MAKE) check-app
	cd experiments/durable-execution && test -z "$$(gofmt -l .)" && go mod verify && go vet ./...
	cd experiments/git-compose && test -z "$$(gofmt -l .)" && go mod verify && go vet ./...
	cd experiments/fleet-capacity && test -z "$$(gofmt -l .)" && go mod verify && go vet ./...

verify:
	bash experiments/durable-execution/verify.sh
	bash experiments/git-compose/verify.sh
	$(MAKE) verify-canvas
	$(MAKE) verify-app

verify-canvas:
	pnpm --filter @astilba/canvas-spike verify

verify-git:
	bash experiments/git-compose/verify.sh

verify-host:
	cd experiments/durable-execution && sudo --preserve-env=GOCACHE,GOMODCACHE env PATH=/opt/astilba-plat4/go/bin:/usr/bin:/bin CGO_ENABLED=1 PLAT4_HOST_TEST=1 PLAT4_ARCH="$(PLAT4_ARCH)" /opt/astilba-plat4/go/bin/go test -race -count=1 -timeout=8m -v -run '^TestHostRuntime$$' .

verify-build:
	cd experiments/durable-execution && sudo --preserve-env=GOCACHE,GOMODCACHE env PATH=/opt/astilba-plat4/go/bin:/usr/bin:/bin CGO_ENABLED=1 PLAT4_HOST_TEST=1 PLAT4_ARCH="$(PLAT4_ARCH)" PLAT5_HOST_TEST=1 /opt/astilba-plat4/go/bin/go test -race -count=1 -timeout=12m -v -run '^Test(BuildArtifacts|PostgresRestore)$$' .

check-ci:
	node --test scripts/ci-plan.test.mjs scripts/docker-hub-mirror.test.mjs scripts/native-lanes.test.mjs scripts/app-lanes.test.mjs scripts/lane-budget.test.mjs scripts/vulnerability-scan.test.mjs scripts/pin-report.test.mjs scripts/image-registry.test.mjs scripts/pin-sources.test.mjs scripts/report-issue.test.mjs scripts/scheduled-report.test.mjs scripts/schedule-watch.test.mjs scripts/fetch-attempts.test.mjs scripts/install-pnpm.test.mjs scripts/pin-alignment.test.mjs scripts/go-release-age.test.mjs scripts/release-age.test.mjs scripts/npm-release-changes.test.mjs scripts/public-suffix-list.test.mjs
	node scripts/native-lanes.mjs
	node scripts/app-lanes.mjs
	node scripts/pin-alignment.mjs

# Both run, so a finding cannot hide a failing Public Suffix List check.
check-vulnerabilities:
	status=0; node scripts/vulnerability-scan.mjs || status=1; node scripts/public-suffix-list.mjs --check || status=1; exit $$status

report-pins:
	node scripts/pin-report.mjs

check-lane-budget:
	node scripts/lane-budget.mjs

check-hooks:
	node --test .claude/hooks/hooks.test.mjs

check-source-size:
	node --test scripts/source-size.test.mjs
	node scripts/source-size.mjs

check-inline-sql:
	node --test scripts/inline-sql.test.mjs
	node scripts/inline-sql.mjs

check-app: check-ci check-hooks check-source-size check-inline-sql
	@for file in scripts/platform-*.mjs; do node --check "$$file" || exit 1; done
	node --test scripts/platform-generate-test.mjs scripts/platform-dev.test.mjs scripts/test-ports.test.mjs
	cd services/platform && test -z "$$(gofmt -l .)" && go mod verify && go vet ./... && go tool staticcheck ./... && go run ./internal/lint/astilba-lint -test=false ./... && go run ./internal/lint/astilba-lint -jsonguard -jsontag ./... && go test -short ./...
	pnpm generate:check
	pnpm --filter @astilba/dashboard check

verify-app: verify-app-core
	pnpm --filter @astilba/dashboard test:browser --project=chromium
	pnpm --filter @astilba/dashboard test:browser --project=webkit
	pnpm --filter @astilba/dashboard storybook:test

verify-app-core: verify-app-build
	$(MAKE) -j17 verify-app-go-a verify-app-go-b verify-app-go-c verify-app-go-d-to-l verify-app-go-m-to-o verify-app-go-p verify-app-go-q-to-r verify-app-go-s-to-z verify-app-go-operations verify-app-go-automation verify-app-go-crosshost verify-app-go-preview verify-app-go-network verify-app-go-revoked-host verify-app-go-revoked-primary verify-app-go-managed-keys verify-app-go-account-checks

verify-app-build: check-app
	pnpm agent:build
	pnpm cli:build
	pnpm --filter @astilba/dashboard build

# These select across every package, because the -skip of s-to-z reaches every package.
verify-app-go-a:
	cd services/platform && go test -race -count=1 -v -timeout=15m -run '$(APP_A_TESTS)' -skip '$(APP_FAMILY_TESTS)' ./...

verify-app-go-b:
	cd services/platform && go test -race -count=1 -v -timeout=15m -run '$(APP_B_TESTS)' -skip '$(APP_FAMILY_TESTS)' ./...

verify-app-go-c:
	cd services/platform && go test -race -count=1 -v -timeout=15m -run '$(APP_C_TESTS)' -skip '$(APP_FAMILY_TESTS)' ./...

verify-app-go-d-to-l:
	cd services/platform && go test -race -count=1 -v -timeout=15m -run '$(APP_D_TO_L_TESTS)' -skip '$(APP_FAMILY_TESTS)' ./...

verify-app-go-m-to-o:
	cd services/platform && go test -race -count=1 -v -timeout=15m -run '$(APP_M_TO_O_TESTS)' -skip '$(APP_FAMILY_TESTS)' ./...

verify-app-go-p:
	cd services/platform && go test -race -count=1 -v -timeout=15m -run '$(APP_P_TESTS)' -skip '$(APP_FAMILY_TESTS)' ./...

verify-app-go-q-to-r:
	cd services/platform && go test -race -count=1 -v -timeout=15m -run '$(APP_Q_TO_R_TESTS)' -skip '$(APP_FAMILY_TESTS)' ./...

verify-app-go-s-to-z:
	cd services/platform && go test -race -count=1 -v -timeout=15m -skip '$(APP_FAMILY_TESTS)|$(APP_A_TESTS)|$(APP_B_TESTS)|$(APP_C_TESTS)|$(APP_D_TO_L_TESTS)|$(APP_M_TO_O_TESTS)|$(APP_P_TESTS)|$(APP_Q_TO_R_TESTS)' ./...

verify-app-go-operations:
	cd services/platform && go test -race -count=1 -v -timeout=15m -run '$(APP_OPERATIONS_TESTS)' ./...

verify-app-go-automation:
	cd services/platform && go test -race -count=1 -v -timeout=15m -run '$(APP_AUTOMATION_TESTS)' ./...

verify-app-go-crosshost:
	cd services/platform && go test -race -count=1 -v -timeout=15m -run '$(APP_COORDINATION_TESTS)' ./internal/integration

verify-app-go-preview:
	cd services/platform && go test -race -count=1 -v -timeout=15m -run '$(APP_PREVIEW_RECOVERY_TESTS)' ./internal/integration

verify-app-go-network:
	cd services/platform && go test -race -count=1 -v -timeout=15m -run '$(APP_NETWORK_TESTS)' ./internal/integration

verify-app-go-revoked-host:
	cd services/platform && go test -race -count=1 -v -timeout=15m -run '$(APP_REVOKED_HOST_TESTS)' ./internal/integration

verify-app-go-revoked-primary:
	cd services/platform && go test -race -count=1 -v -timeout=15m -run '$(APP_REVOKED_PRIMARY_TESTS)' ./internal/integration

verify-app-go-managed-keys:
	cd services/platform && go test -race -count=1 -v -timeout=15m -run '$(APP_MANAGED_KEY_TESTS)' ./internal/integration

verify-app-go-account-checks:
	cd services/platform && go test -race -count=1 -v -timeout=15m -run '$(APP_ACCOUNT_CHECK_TESTS)' ./internal/integration

verify-image:
	pnpm app:image-test

# The native suites publish the same ingress ports, so they run one at a time on a host.
verify-agent-host:
	$(MAKE) verify-agent-host-recovery
	$(MAKE) verify-agent-host-core
	$(MAKE) verify-agent-host-crosshost
	$(MAKE) verify-agent-host-visual
	$(MAKE) verify-agent-host-upgrade
	$(MAKE) verify-agent-host-upgrade-faults

verify-agent-host-core:
	cd services/platform && $(NATIVE_GO) ASTILBA_NATIVE_NETWORK=1 ASTILBA_NATIVE_AGENT=1 /opt/astilba-plat4/go/bin/go test -race -count=1 -timeout=5m -v -run '^TestNative(ManagedLinks|NetworkKeySealedToTheMachine)$$' ./internal/hostnetwork
	cd services/platform && $(NATIVE_AGENT_GO) -timeout=30m -run '^TestNative(ComposeDeployment|Pipeline|PullRefusesBlobsUnlikeTheirDescriptors|PullWatchStopsAPullBeyondItsMeasure|PullPutsAMultiPlatformImageInDocker|DockerPullEndsWhenItsRegistryStalls|ComposePullPolicyKeepsRunningContainers|BuilderConfinement|BuildNetwork|ReleaseCommandTransport|RouteBackendConversion|LargeEnvironmentsLeaveRoomForOthers|FailedPublishKeepsOtherTraffic|RoutedPoolServesOnceReady|UnreachablePoolFailsItsPublish|RedirectedProbeLeavesNothing|FullProbeRoundPasses|UpgradedHostKeepsItsRoutes|FailedReconciliationReplacesAChangedProxy|UnpullableProxyImageKeepsServing|InterruptedHostChangeRecreatesTheProxyOnce|FailedPublishRestoresTheProxyGateway|FailedReleaseKeepsAChangedProxyUntrusted|OwnerAllowlistTurnsAwayOtherUnits|TakeoverMovesTheProxyOntoTheGateway|TakeoverLeavesAReadyProxyRunning|TakeoverWithoutRoutesStartsAPortlessProxy|FailedTakeoverKeepsThePreviousRoutes|InterruptedTakeoverIsPutBack|TakeoverOnAFullHostChangesNothing|RecoveryRestore|RestoreHoldsTheClusterToItsDump|CrashLeavesNoRepositoryAccessOrStaging|InterruptedBackupInstallRunsAgain|PreviewEnvironment|TroubleshootingTarget|TroubleshootingSession|TroubleshootingShellExit|TroubleshootingIdleLimit|TroubleshootingRefusals|TroubleshootingCrashCleanup|TroubleshootingEndsSurvivors|TroubleshootingStalledInput|TroubleshootingNoShell|TroubleshootingShellChoice|JournalSealedToTheMachine|PostgresReleases)$$' ./internal/agent
	cd services/platform && $(NATIVE_AGENT_GO) -timeout=10m -run '^TestNativeTroubleshooting(Service|Proxies)$$' ./internal/integration

verify-agent-host-crosshost:
	cd services/platform && $(NATIVE_AGENT_GO) -timeout=30m -run '^TestNative(CrossHostDeployment|CrossHostTakeover|CompletionWaitsForAWritersHealthCheck|BackupOfStoppedWriter|CoordinatedBackupStops|WriterStillStoppingWhenTheAgentStopsRunsAgain|AgentStopsWithinItsBudgetOnAStalledDocker|RefusedReservationOfStoppedWriterCompletes|BackupOfWriterFailingItsHealthCheck|BackupOfWriterFailingItsReadiness|ReservationRefusesChangedConfiguration|PauseRefusesAWriterStoppedSinceReserving|WriterAlreadyFailingThatCannotRestart|AcceptingAWriterThatCannotStart|AcceptingAWriterThatDoesNotComeBack|CompletionWaitsForTheProxyToRouteAResumedWriter|AcceptingRoutesTheProxyCannotRouteTo|ReservationRefusesAProxyThatCannotReport|ReservationConvertsBareBackends|CompletionReleasesWithoutAnotherHostsServer|LateCompletionReleasesTheReservation|LateCompletionKeepsAnUnconfirmedReservation|LateRestoreLeavesTheSourceToResume|LateRetirementAndCompletionReleaseTheReservation|LatePublicationLeavesTheHostToAbort)$$' ./internal/agent
	cd services/platform && $(NATIVE_AGENT_GO) -timeout=10m -run '^TestNativeCrossHostDrainedRecovery$$' ./internal/integration

verify-agent-host-recovery:
	cd services/platform && $(NATIVE_AGENT_GO) -timeout=15m -run '^TestNative(AgentService|TroubleshootingEndToEnd|CrossHostOlderBackupRecovery|CrossHostUpgradeRecovery)$$' ./internal/integration

verify-agent-host-visual:
	cd services/platform && $(NATIVE_AGENT_GO) -timeout=30m -run '^TestNative(VisualDeployment|DeploymentRecreatesAnUnfinishedCluster|HostRunsFiftyRoutedEnvironments|OwnerPoolHoldsManagedNetworks|FullHostRefusesAnotherEnvironment)$$' ./internal/agent

verify-agent-host-upgrade:
	cd services/platform && $(NATIVE_AGENT_GO) -timeout=30m -run '^TestNativeSupportedMajorUpgrades$$' ./internal/agent

verify-agent-host-upgrade-faults:
	cd services/platform && $(NATIVE_AGENT_GO) -timeout=30m -run '^TestNativeInterruptedUpgrade(PreparationReturns|CutoverReconciles)$$' ./internal/agent

# The real idle limit and maximum through every proxy, which takes more than 75 minutes.
verify-troubleshooting-soak:
	cd services/platform && $(NATIVE_GO) PLAT_APP_DOCKER_HOST=unix:///run/astilba-plat4/docker.sock ASTILBA_NATIVE_AGENT=1 ASTILBA_NATIVE_SOAK=1 /opt/astilba-plat4/go/bin/go test -race -count=1 -v -parallel=3 -timeout=100m -run '^TestTroubleshootingProxySoak$$' ./internal/integration

verify-agent-colima:
	bash scripts/native-agent-colima.sh '$(value PLAT_AGENT_COLIMA_PROFILE)' '$(value PLAT_AGENT_TESTS)'

# The local stack: management, dashboard and an enrolled agent in a disposable Colima VM.
# See docs/local-development.md.
PLAT_DEV_COLIMA_PROFILE ?= astilba-dev
PLAT_DEV_CUSTODY ?= file

dev:
	pnpm dev --vm '$(value PLAT_DEV_COLIMA_PROFILE)' --custody '$(value PLAT_DEV_CUSTODY)'

dev-wipe:
	pnpm dev --vm '$(value PLAT_DEV_COLIMA_PROFILE)' --wipe
