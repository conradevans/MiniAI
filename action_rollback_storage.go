package main

import (
	"fmt"
	"time"

	actiondomain "miniai/internal/actiondomain"
)

func (s *chatStore) reserveRollbackDeploymentDispatch(
	proposal ActionProposal,
) (storedActionProposal, error) {
	if err := actiondomain.ValidateRollbackExecutionFoundation(proposal); err != nil ||
		proposal.State() != ActionStateAuthorized {

		return storedActionProposal{}, fmt.Errorf("%w: proposal is not an authorized rollback action", errActionExecutionNotAllowed)
	}
	eventID, err := newActionEventID()
	if err != nil {
		return storedActionProposal{}, err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return storedActionProposal{}, err
	}
	defer func() { _ = tx.Rollback() }()
	record, events, err := loadActionProposal(tx, proposal.ID())
	if err != nil {
		return storedActionProposal{}, err
	}
	if err := actiondomain.ValidateRollbackExecutionFoundation(record.Proposal); err != nil ||
		!record.SupportsExecution || record.Proposal.State() != ActionStateAuthorized ||
		!sameRollbackExecutionProposal(proposal, record.Proposal) {

		return storedActionProposal{}, fmt.Errorf("%w: stored proposal is not the authorized rollback supplied", errActionExecutionNotAllowed)
	}
	if _, err := transitionActionProposal(record.Proposal, ActionStateExecuting); err != nil {
		return storedActionProposal{}, fmt.Errorf("%w: %v", errActionExecutionNotAllowed, err)
	}
	now := actionExecutionTimestamp(record.UpdatedAt)
	result, err := tx.Exec(
		`UPDATE action_proposals SET current_state = ?, updated_at = ?
		 WHERE action_id = ? AND current_state = ?`,
		ActionStateExecuting, encodeDBTime(now), proposal.ID(), ActionStateAuthorized,
	)
	if err != nil {
		return storedActionProposal{}, err
	}
	affected, err := result.RowsAffected()
	if err != nil || affected != 1 {
		return storedActionProposal{}, errActionPersistenceConflict
	}
	if _, err := tx.Exec(
		`INSERT INTO action_events(
			event_id, action_id, ordinal, event_type, from_state, to_state, created_at
		 ) VALUES(?,?,?,?,?,?,?)`,
		eventID, proposal.ID(), len(events), ActionEventExecutionDispatchReserved,
		ActionStateAuthorized, ActionStateExecuting, encodeDBTime(now),
	); err != nil {
		return storedActionProposal{}, fmt.Errorf("%w: append rollback dispatch reservation", errActionPersistenceConflict)
	}
	if err := tx.Commit(); err != nil {
		return storedActionProposal{}, err
	}
	return s.getActionProposal(proposal.ID())
}

func (s *chatStore) completeRollbackDeploymentSuccess(
	id ActionID,
	dispatchStartedAt time.Time,
) (storedActionProposal, error) {
	return s.completeRollbackDeployment(
		id, ActionStateSucceeded, "", dispatchStartedAt, true, false,
	)
}

func (s *chatStore) completeRollbackDeploymentPreconditionFailure(id ActionID) (storedActionProposal, error) {
	return s.completeRollbackDeployment(
		id, ActionStateFailed, ActionExecutionFailurePreconditionChanged,
		time.Time{}, false, true,
	)
}

func (s *chatStore) completeRollbackDeploymentFailure(
	id ActionID,
	category ActionExecutionFailureCategory,
) (storedActionProposal, error) {
	if category == ActionExecutionFailurePreconditionChanged {
		return storedActionProposal{}, errActionExecutionCompletionNotAllowed
	}
	return s.completeRollbackDeployment(
		id, ActionStateFailed, category, time.Time{}, false, false,
	)
}

func (s *chatStore) completeRollbackDeployment(
	id ActionID,
	terminal ActionState,
	category ActionExecutionFailureCategory,
	dispatchStartedAt time.Time,
	dispatched bool,
	precondition bool,
) (storedActionProposal, error) {
	if terminal != ActionStateSucceeded && terminal != ActionStateFailed {
		return storedActionProposal{}, errActionExecutionCompletionNotAllowed
	}
	if terminal == ActionStateSucceeded && (category != "" || !dispatched || precondition) {
		return storedActionProposal{}, errActionExecutionCompletionNotAllowed
	}
	if terminal == ActionStateFailed && (!actiondomain.ValidExecutionFailureCategory(category) ||
		(precondition != (category == ActionExecutionFailurePreconditionChanged))) {

		return storedActionProposal{}, errActionExecutionCompletionNotAllowed
	}
	if dispatched {
		dispatchStartedAt = dispatchStartedAt.UTC()
		if dispatchStartedAt.IsZero() {
			return storedActionProposal{}, errActionExecutionCompletionNotAllowed
		}
	} else if !dispatchStartedAt.IsZero() {
		return storedActionProposal{}, errActionExecutionCompletionNotAllowed
	}
	tx, err := s.db.Begin()
	if err != nil {
		return storedActionProposal{}, err
	}
	defer func() { _ = tx.Rollback() }()
	record, events, err := loadActionProposal(tx, id)
	if err != nil {
		return storedActionProposal{}, err
	}
	if err := actiondomain.ValidateRollbackExecutionFoundation(record.Proposal); err != nil ||
		!record.SupportsExecution || record.Proposal.State() != ActionStateExecuting ||
		record.OutcomeRecordedAt != nil || record.ExecutionStartedAt != nil {

		return storedActionProposal{}, fmt.Errorf("%w: rollback is not dispatch-reserved", errActionExecutionCompletionNotAllowed)
	}
	if _, err := transitionActionProposal(record.Proposal, terminal); err != nil {
		return storedActionProposal{}, fmt.Errorf("%w: %v", errActionExecutionCompletionNotAllowed, err)
	}
	now := actionExecutionTimestamp(record.UpdatedAt)
	if dispatched && dispatchStartedAt.Before(record.UpdatedAt) {
		return storedActionProposal{}, errActionExecutionCompletionNotAllowed
	}
	if now.Before(dispatchStartedAt) {
		now = dispatchStartedAt
	}
	result, err := tx.Exec(
		`UPDATE action_proposals SET current_state = ?, updated_at = ?
		 WHERE action_id = ? AND current_state = ?`,
		terminal, encodeDBTime(now), id, ActionStateExecuting,
	)
	if err != nil {
		return storedActionProposal{}, err
	}
	affected, err := result.RowsAffected()
	if err != nil || affected != 1 {
		return storedActionProposal{}, errActionPersistenceConflict
	}
	ordinal := len(events)
	if dispatched {
		startedID, err := newActionEventID()
		if err != nil {
			return storedActionProposal{}, err
		}
		if _, err := tx.Exec(
			`INSERT INTO action_events(
				event_id, action_id, ordinal, event_type, from_state, to_state, created_at
			 ) VALUES(?,?,?,?,?,?,?)`,
			startedID, id, ordinal, ActionEventExecutionStarted,
			ActionStateExecuting, ActionStateExecuting, encodeDBTime(dispatchStartedAt),
		); err != nil {
			return storedActionProposal{}, fmt.Errorf("%w: append rollback execution start", errActionPersistenceConflict)
		}
		ordinal++
	}
	resultID, err := newActionEventID()
	if err != nil {
		return storedActionProposal{}, err
	}
	eventType := ActionEventExecutionSucceeded
	if terminal == ActionStateFailed {
		eventType = ActionEventExecutionFailed
	}
	if precondition {
		eventType = ActionEventExecutionPreconditionFailed
	}
	if terminal == ActionStateSucceeded {
		_, err = tx.Exec(
			`INSERT INTO action_events(
				event_id, action_id, ordinal, event_type, from_state, to_state, created_at
			 ) VALUES(?,?,?,?,?,?,?)`,
			resultID, id, ordinal, eventType,
			ActionStateExecuting, terminal, encodeDBTime(now),
		)
	} else {
		_, err = tx.Exec(
			`INSERT INTO action_events(
				event_id, action_id, ordinal, event_type, from_state, to_state,
				failure_category, created_at
			 ) VALUES(?,?,?,?,?,?,?,?)`,
			resultID, id, ordinal, eventType,
			ActionStateExecuting, terminal, category, encodeDBTime(now),
		)
	}
	if err != nil {
		return storedActionProposal{}, fmt.Errorf("%w: append rollback terminal event", errActionPersistenceConflict)
	}
	if err := tx.Commit(); err != nil {
		return storedActionProposal{}, err
	}
	return s.getActionProposal(id)
}

func (s *chatStore) recordRollbackDeploymentUnknown(
	id ActionID,
	dispatchStartedAt time.Time,
	category ActionExecutionFailureCategory,
) (storedActionProposal, error) {
	if !actiondomain.ValidExecutionFailureCategory(category) ||
		category == ActionExecutionFailurePreconditionChanged {

		return storedActionProposal{}, errActionExecutionCompletionNotAllowed
	}
	dispatchStartedAt = dispatchStartedAt.UTC()
	if dispatchStartedAt.IsZero() {
		return storedActionProposal{}, errActionExecutionCompletionNotAllowed
	}
	tx, err := s.db.Begin()
	if err != nil {
		return storedActionProposal{}, err
	}
	defer func() { _ = tx.Rollback() }()
	record, events, err := loadActionProposal(tx, id)
	if err != nil {
		return storedActionProposal{}, err
	}
	if err := actiondomain.ValidateRollbackExecutionFoundation(record.Proposal); err != nil ||
		!record.SupportsExecution || record.Proposal.State() != ActionStateExecuting ||
		record.OutcomeRecordedAt != nil || record.ExecutionStartedAt != nil {

		return storedActionProposal{}, errActionExecutionCompletionNotAllowed
	}
	now := actionExecutionTimestamp(record.UpdatedAt)
	if dispatchStartedAt.Before(record.UpdatedAt) {
		return storedActionProposal{}, errActionExecutionCompletionNotAllowed
	}
	if now.Before(dispatchStartedAt) {
		now = dispatchStartedAt
	}
	startedID, err := newActionEventID()
	if err != nil {
		return storedActionProposal{}, err
	}
	unknownID, err := newActionEventID()
	if err != nil {
		return storedActionProposal{}, err
	}
	if _, err := tx.Exec(
		`INSERT INTO action_events(event_id, action_id, ordinal, event_type, from_state, to_state, created_at)
		 VALUES(?,?,?,?,?,?,?)`,
		startedID, id, len(events), ActionEventExecutionStarted,
		ActionStateExecuting, ActionStateExecuting, encodeDBTime(dispatchStartedAt),
	); err != nil {
		return storedActionProposal{}, err
	}
	if _, err := tx.Exec(
		`INSERT INTO action_events(event_id, action_id, ordinal, event_type, from_state, to_state, failure_category, created_at)
		 VALUES(?,?,?,?,?,?,?,?)`,
		unknownID, id, len(events)+1, ActionEventExecutionOutcomeUnknown,
		ActionStateExecuting, ActionStateExecuting, category, encodeDBTime(now),
	); err != nil {
		return storedActionProposal{}, err
	}
	result, err := tx.Exec(
		`UPDATE action_proposals SET updated_at = ? WHERE action_id = ? AND current_state = ?`,
		encodeDBTime(now), id, ActionStateExecuting,
	)
	if err != nil {
		return storedActionProposal{}, err
	}
	affected, err := result.RowsAffected()
	if err != nil || affected != 1 {
		return storedActionProposal{}, errActionPersistenceConflict
	}
	if err := tx.Commit(); err != nil {
		return storedActionProposal{}, err
	}
	return s.getActionProposal(id)
}

func sameRollbackExecutionProposal(left, right ActionProposal) bool {
	if left.ID() != right.ID() || left.Kind() != right.Kind() ||
		left.Origin() != right.Origin() || left.Target() != right.Target() ||
		left.State() != right.State() || !left.CreatedAt().Equal(right.CreatedAt()) {

		return false
	}
	leftArguments, leftOK := left.Arguments().(RollbackDeploymentArguments)
	rightArguments, rightOK := right.Arguments().(RollbackDeploymentArguments)
	return leftOK && rightOK && leftArguments == rightArguments
}
