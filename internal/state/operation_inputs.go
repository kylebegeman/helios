package state

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// CheckReadable checks the existing connection for SQLite corruption. Limit the
// result to the first problem, since any problem prevents artifact collection.
func (s *Store) CheckReadable(ctx context.Context) error {
	var result string
	if err := s.db.QueryRowContext(ctx, "PRAGMA quick_check(1)").Scan(&result); err != nil {
		return err
	}
	if result != "ok" {
		return fmt.Errorf("invalid SQLite state: %s", result)
	}
	return nil
}

// OperationInputFilter selects unfinished operations and, optionally, operations
// that finished after FinishedAfter. Setting Kind and Target instead selects the
// entire history for one recovery reservation, even if its owner is terminal.
type OperationInputFilter struct {
	FinishedAfter *time.Time
	Kind, Target  string
}

// VisitOperationInputs streams only the journal fields needed for file retention.
// The visitor must not issue another query on the store while these rows are open.
func (s *Store) VisitOperationInputs(ctx context.Context, filter OperationInputFilter, visit func(id, kind string, status OperationStatus, input json.RawMessage) error) error {
	// Normal API requests are limited to 1 MiB. Allow larger local operations
	// while refusing an oversized record before transferring it from SQLite.
	const maxInput = 8 << 20
	query := `SELECT CASE WHEN octet_length(id) <= 1024 THEN id END,
		CASE WHEN octet_length(kind) <= 1024 THEN kind END,
		CASE WHEN octet_length(status) <= 32 THEN status END, finished_at,
		CASE WHEN octet_length(input) <= ? THEN input END FROM operations WHERE `
	args := []any{maxInput}
	if filter.Kind != "" || filter.Target != "" {
		if filter.Kind == "" || filter.Target == "" {
			return errors.New("operation input history needs both kind and target")
		}
		query += "kind = ? AND target = ?"
		args = append(args, filter.Kind, filter.Target)
	} else {
		query += "status IS NULL OR status NOT IN (?, ?, ?)"
		args = append(args, Succeeded, Failed, Compensated)
		if filter.FinishedAfter != nil {
			// An unknown finish time cannot establish that a use is old.
			query += " OR finished_at <= 0 OR finished_at IS NULL OR finished_at > ?"
			args = append(args, unix(*filter.FinishedAfter))
		}
	}
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id, kind string
		var status OperationStatus
		var finishedAt int64
		var raw []byte
		if err := rows.Scan(&id, &kind, &status, &finishedAt, &raw); err != nil {
			return err
		}
		if id == "" || kind == "" || (!status.Final() && status != Planned && status != Applying) {
			return fmt.Errorf("invalid journal record for operation %q (kind %q, status %q)", id, kind, status)
		}
		if status.Final() && finishedAt <= 0 {
			return fmt.Errorf("operation %s (%s) lacks a valid finish time", id, kind)
		}
		if !json.Valid(raw) {
			return fmt.Errorf("operation %s (%s) has invalid or oversized input", id, kind)
		}
		if err := visit(id, kind, status, raw); err != nil {
			return err
		}
	}
	return rows.Err()
}
