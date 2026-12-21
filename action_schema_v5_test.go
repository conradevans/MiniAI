package main

import (
	"errors"
	"path/filepath"
	"reflect"
	"testing"

	actiondomain "miniai/internal/actiondomain"
)

func TestActionSchemaV5MigratesProductionShapedV4WithoutChangingAuditRows(t *testing.T) {
	path := filepath.Join(t.TempDir(), "production-v4.db")
	store, err := openChatStore(path)
	if err != nil {
		t.Fatal(err)
	}
	historyIDs := make([]string, 0, 32)
	for index := 0; index < 32; index++ {
		history := startAdminActionHistory(t, store, "schema v4 production fixture")
		if _, err := store.db.Exec(
			`UPDATE history_entries SET status='succeeded', completed_at=started_at WHERE id=?`,
			history.ID,
		); err != nil {
			t.Fatal(err)
		}
		historyIDs = append(historyIDs, history.ID)
	}

	fixtureIDs := []ActionID{
		"action_6b29ccf5ff1eb4312a2c5b6769be8e90",
		"action_ec81dad4db3e2a1d536c326bb78860a6",
		"action_a8047de7d06225c0e6db08be367fe651",
		"action_b845e58f1426fb3f6362451bc6c71ae8",
		"action_0ef0b9ae027bc192714520136c5a61ca",
		"action_10000000000000000000000000000001",
		"action_10000000000000000000000000000002",
		"action_10000000000000000000000000000003",
	}
	records := make([]storedActionProposal, 0, len(fixtureIDs))

	// Event totals intentionally match production: 2+3+4+2+4+4+4+2 = 25.
	rollbackCancelled := mustCreateAction(t, store, actionProposalCreateInput{
		Kind: ActionKindRollbackDeployment, Origin: ActionOriginDirectUser,
		Target:    ActionTarget{Type: ActionTargetApplication, ID: "miniai-restart-canary"},
		Arguments: RollbackDeploymentArguments{}, HistoryEntryID: historyIDs[0],
		CreatedAt: actionTestTime(),
	})
	rollbackCancelled, err = store.cancelAction(rollbackCancelled.Proposal.ID())
	if err != nil {
		t.Fatal(err)
	}
	records = append(records, rollbackCancelled)

	directSuccess := createV4RestartFixture(t, store, historyIDs[1], ActionOriginDirectUser, "success")
	records = append(records, directSuccess)
	records = append(records, createV4RestartFixture(t, store, historyIDs[2], ActionOriginAssistantSuggested, "success"))

	rollbackAssistant := mustCreateAction(t, store, actionProposalCreateInput{
		Kind: ActionKindRollbackDeployment, Origin: ActionOriginAssistantSuggested,
		Target:    ActionTarget{Type: ActionTargetApplication, ID: "miniai-restart-canary"},
		Arguments: RollbackDeploymentArguments{}, HistoryEntryID: historyIDs[3],
		CreatedAt: actionTestTime(),
	})
	rollbackAssistant, err = store.cancelAction(rollbackAssistant.Proposal.ID())
	if err != nil {
		t.Fatal(err)
	}
	records = append(records, rollbackAssistant)
	records = append(records, createV4RestartFixture(t, store, historyIDs[4], ActionOriginAssistantSuggested, "failure"))
	records = append(records, createV4RestartFixture(t, store, historyIDs[5], ActionOriginAssistantSuggested, "unknown"))
	records = append(records, createV4RestartFixture(t, store, historyIDs[6], ActionOriginAssistantSuggested, "success"))
	records = append(records, createV4RestartFixture(t, store, historyIDs[7], ActionOriginAssistantSuggested, "authorized"))

	for index, record := range records {
		replaceActionFixtureID(t, store, record.Proposal.ID(), fixtureIDs[index])
	}
	// Schema v4 predates rollback execution authority. Preserve its exact legacy
	// metadata while current code permits read-only restoration without granting it.
	if _, err := store.db.Exec(
		`UPDATE action_proposals SET supports_execution=0 WHERE action_kind=?`,
		ActionKindRollbackDeployment,
	); err != nil {
		t.Fatal(err)
	}

	convertActionEventsToV4Fixture(t, store)
	before := actionAuditSnapshot(t, store)
	assertActionProductionFixtureCounts(t, store, 32, 8, 25)
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	reopened, err := openChatStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if !reflect.DeepEqual(before, actionAuditSnapshot(t, reopened)) {
		t.Fatal("v4 to v5 migration altered proposal/event/History bytes")
	}
	assertActionProductionFixtureCounts(t, reopened, 32, 8, 25)
	var version int
	if err := reopened.db.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil || version != 5 {
		t.Fatalf("version=%d err=%v", version, err)
	}
	var integrity string
	if err := reopened.db.QueryRow(`PRAGMA integrity_check`).Scan(&integrity); err != nil || integrity != "ok" {
		t.Fatalf("integrity=%q err=%v", integrity, err)
	}
	var foreignKeyViolations int
	if err := reopened.db.QueryRow(`SELECT COUNT(*) FROM pragma_foreign_key_check`).Scan(&foreignKeyViolations); err != nil || foreignKeyViolations != 0 {
		t.Fatalf("foreign key violations=%d err=%v", foreignKeyViolations, err)
	}
	for _, id := range fixtureIDs {
		if _, err := reopened.getActionProposal(id); err != nil {
			t.Fatalf("restoring v4 fixture %s: %v", id, err)
		}
	}
	legacyRollback, err := reopened.getActionProposal(fixtureIDs[0])
	if err != nil || legacyRollback.SupportsExecution ||
		legacyRollback.Proposal.Arguments() != (RollbackDeploymentArguments{}) {

		t.Fatalf("legacy rollback=%+v err=%v", legacyRollback, err)
	}
	if _, err := newRollbackDeploymentExecutor(reopened, &recordingMiniDeployRollbacker{}).Execute(
		t.Context(), legacyRollback.Proposal,
	); !errors.Is(err, errRollbackDeploymentExecutionNotAllowed) {

		t.Fatalf("legacy rollback gained execution authority: %v", err)
	}
}

func createV4RestartFixture(
	t *testing.T,
	store *chatStore,
	historyID string,
	origin ActionOrigin,
	terminal string,
) storedActionProposal {
	t.Helper()
	record := mustCreateAction(t, store, actionProposalCreateInput{
		Kind: ActionKindRestartApplication, Origin: origin,
		Target:    ActionTarget{Type: ActionTargetApplication, ID: "miniai-restart-canary"},
		Arguments: RestartApplicationArguments{}, HistoryEntryID: historyID,
		CreatedAt: actionTestTime(),
	})
	var err error
	if origin == ActionOriginAssistantSuggested {
		record, err = store.confirmAction(record.Proposal.ID())
		if err != nil {
			t.Fatal(err)
		}
	}
	if terminal == "authorized" {
		return record
	}
	record, err = store.beginRestartApplicationExecution(record.Proposal)
	if err != nil {
		t.Fatal(err)
	}
	switch terminal {
	case "success":
		record, err = store.completeRestartApplicationSuccess(record.Proposal.ID())
	case "failure":
		record, err = store.completeRestartApplicationFailure(
			record.Proposal.ID(), ActionExecutionFailureUpstreamRejected,
		)
	case "unknown":
		record, err = store.recordRestartApplicationUnknown(
			record.Proposal.ID(), ActionExecutionFailureTimeout,
		)
	default:
		t.Fatalf("unknown v4 fixture terminal %q", terminal)
	}
	if err != nil {
		t.Fatal(err)
	}
	return record
}

func replaceActionFixtureID(t *testing.T, store *chatStore, oldID, newID ActionID) {
	t.Helper()
	tx, err := store.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.Exec(`PRAGMA defer_foreign_keys=ON`); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(`UPDATE action_events SET action_id=? WHERE action_id=?`, newID, oldID); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(`UPDATE action_proposals SET action_id=? WHERE action_id=?`, newID, oldID); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

func convertActionEventsToV4Fixture(t *testing.T, store *chatStore) {
	t.Helper()
	tx, err := store.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	for _, statement := range []string{
		`DROP INDEX action_events_action_ordinal_idx`,
		`DROP INDEX action_events_action_type_idx`,
		`ALTER TABLE action_events RENAME TO action_events_v5_fixture`,
		actionSchemaV4EventsDDL(),
		`INSERT INTO action_events SELECT * FROM action_events_v5_fixture`,
		`DROP TABLE action_events_v5_fixture`,
		actionSchemaV3IndexStatements[1],
		actionSchemaV3IndexStatements[2],
		`PRAGMA user_version = 4`,
	} {
		if _, err := tx.Exec(statement); err != nil {
			t.Fatalf("build v4 fixture: %v", err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

func assertActionProductionFixtureCounts(
	t *testing.T,
	store *chatStore,
	wantHistory, wantProposals, wantEvents int,
) {
	t.Helper()
	for table, want := range map[string]int{
		"history_entries":  wantHistory,
		"action_proposals": wantProposals,
		"action_events":    wantEvents,
	} {
		var got int
		if err := store.db.QueryRow(`SELECT COUNT(*) FROM ` + table).Scan(&got); err != nil || got != want {
			t.Fatalf("%s count=%d want=%d err=%v", table, got, want, err)
		}
	}
	if !actiondomain.ValidExecutionFailureCategory(actiondomain.ExecutionFailurePreconditionChanged) {
		t.Fatal("schema v5 precondition category is not in the closed domain")
	}
}
