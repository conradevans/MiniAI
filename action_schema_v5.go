package main

import (
	"database/sql"
	"fmt"
	"strings"
)

func migrateMiniAIActionSchemaV5(tx *sql.Tx) error {
	eventsDDL := actionSchemaV4EventsDDL()
	eventsDDL = strings.Replace(eventsDDL,
		"'execution_outcome_unknown'", "'execution_outcome_unknown','execution_dispatch_reserved','execution_precondition_failed'", 1)
	eventsDDL = strings.Replace(eventsDDL,
		"'invalid_response','internal_error')", "'invalid_response','internal_error','precondition_changed')", 1)
	eventsDDL = strings.Replace(eventsDDL,
		`OR (event_type = 'execution_started'
				AND from_state IS NOT NULL
				AND from_state = 'authorized' AND to_state = 'executing'
				AND failure_category IS NULL)`,
		`OR (event_type = 'execution_dispatch_reserved'
				AND from_state IS NOT NULL
				AND from_state = 'authorized' AND to_state = 'executing'
				AND failure_category IS NULL)
			OR (event_type = 'execution_precondition_failed'
				AND from_state IS NOT NULL
				AND from_state = 'executing' AND to_state = 'failed'
				AND failure_category = 'precondition_changed')
			OR (event_type = 'execution_started'
				AND from_state IS NOT NULL
				AND ((from_state = 'authorized' AND to_state = 'executing')
					OR (from_state = 'executing' AND to_state = 'executing'))
				AND failure_category IS NULL)`, 1)

	for _, statement := range []string{
		`DROP INDEX action_events_action_ordinal_idx`,
		`DROP INDEX action_events_action_type_idx`,
		`ALTER TABLE action_events RENAME TO action_events_v4`,
		eventsDDL,
		`INSERT INTO action_events SELECT * FROM action_events_v4`,
		`DROP TABLE action_events_v4`,
		actionSchemaV3IndexStatements[1],
		actionSchemaV3IndexStatements[2],
	} {
		if _, err := tx.Exec(statement); err != nil {
			return fmt.Errorf("migrate action audit schema version 5: %w", err)
		}
	}
	return nil
}
