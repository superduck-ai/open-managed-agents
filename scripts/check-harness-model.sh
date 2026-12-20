set -euo pipefail

quint() {
  npm exec --prefer-offline --yes --package=@informalsystems/quint@0.35.0 -- quint "$@"
}

cd specs/cloud-harness
routing=(stickyDispatch resumeQuota resumeFairness affinityMigration leaseSweep wakeScan dispatchRecovery workerFairness deliveryRecovery rollingDuration leaseTiming poolRenewal claimLock confirmedExit workerSupervisor idleDispatch historyCache)
legacy=(shardOutbox shardOwnership)
models=(harness toolWake outbox sandbox turnQueue queueCancel toolExecution cancellation subagent subagentWake approval approvalExecution budgetHarness budget requestCrash softBudget compactionQueue compaction tieredTranscript transcriptSegments commitUnknown renewal metering ledger replayWait usageRollup pendingCosts settlementLock tokenQueue recoveryQueue recoveryScan recoveryChurn recoveryBatch recoveryIsolation recoveryWorkers recoveryScheduler "${routing[@]}" "${legacy[@]}")
case "${2:-all}" in
  all) ;;
  routing) models=("${routing[@]}") ;;
  *) exit 2 ;;
esac
case "$1" in
  test)
    for model in "${models[@]}"; do
      suite="${model}Scenarios"
      if [[ "$model" == harness ]]; then suite=scenarios; fi
      quint typecheck "$suite.qnt"
      quint test "$suite.qnt" --backend=typescript
    done
    ;;
  verify)
    work=$(mktemp -d)
    trap 'rm -rf "$work"' EXIT
    version=0.62.4
    for model in "${models[@]}"; do
      echo "Checking $model"
      mkdir "$work/$model"
      cp "$model.qnt" Check.cfg "$work/$model/"
      sed "s/^EXTENDS harness$/EXTENDS $model/" Check.tla > "$work/$model/Check.tla"
      (
        cd "$work/$model"
        quint compile "$model.qnt" --target=tlaplus --apalache-version="$version" > "$model.tla"
        java -XX:+UseParallelGC -cp "$HOME/.quint/apalache-dist-$version/apalache/lib/apalache.jar" tlc2.TLC Check.tla
      )
    done
    ;;
  *)
    exit 2
    ;;
esac
