//go:build integration

package taskrunner_test

import (
	"context"
	"database/sql"
	"os"
	"strings"
	"testing"

	"github.com/kniemiec/AiCodAgHar/internal/control-plane/domain"
)

// TestPG_GrafanaReaderGrants checks migration 007 (platform-observability
// design §11, PR F, SEC-5): grafana_reader, which every Grafana viewer can
// query through, reads the task timeline and the task row's operational
// columns, and nothing else: not the task description, prior findings, step
// results or the audit trail, and it cannot write. GRAFANA_READER_DB_DSN
// (deploy/.env.example) must point at the role.
func TestPG_GrafanaReaderGrants(t *testing.T) {
	dsn := os.Getenv("GRAFANA_READER_DB_DSN")
	if dsn == "" {
		t.Skip("GRAFANA_READER_DB_DSN not set; source deploy/.env and run `make migrate` first")
	}
	s := newPGStore(t)
	ctx := context.Background()
	id := uniqueID(t, "grafana")
	if err := s.CreateTask(ctx, domain.Task{ID: id, Type: "new-task", TargetRepo: "o/r", Description: "do-not-show-in-grafana"}); err != nil {
		t.Fatal(err)
	}

	db, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })

	// Controls: the role can read what D3 needs, and the task is there.
	var status, repo string
	if err := db.QueryRowContext(ctx, `SELECT status, target_repo FROM orchestrator.tasks WHERE id = $1`, id).Scan(&status, &repo); err != nil {
		t.Fatalf("grafana_reader cannot read the task row D3 shows (the denials below would prove nothing): %v", err)
	}
	var events int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM orchestrator.task_events WHERE task_id = $1 AND type = 'task.accepted'`, id).Scan(&events); err != nil || events != 1 {
		t.Fatalf("grafana_reader cannot read the task's timeline: count %d, err %v", events, err)
	}

	denied := map[string]string{
		"task description": `SELECT description FROM orchestrator.tasks WHERE id = '` + id + `'`,
		"prior findings":   `SELECT prior_findings FROM orchestrator.tasks WHERE id = '` + id + `'`,
		"whole task row":   `SELECT * FROM orchestrator.tasks WHERE id = '` + id + `'`,
		"step results":     `SELECT structured_result FROM orchestrator.step_runs LIMIT 1`,
		"rounds":           `SELECT count(*) FROM orchestrator.rounds`,
		"audit trail":      `SELECT count(*) FROM audit.invocation_audit`,
		"event insert":     `INSERT INTO orchestrator.task_events (task_id, type) VALUES ('` + id + `', 'x')`,
		"task update":      `UPDATE orchestrator.tasks SET status = 'failed' WHERE id = '` + id + `'`,
	}
	for what, q := range denied {
		rows, err := db.QueryContext(ctx, q)
		if err == nil {
			err = rows.Err()
			for rows.Next() {
			}
			if err == nil {
				err = rows.Err()
			}
			rows.Close()
		}
		if err == nil {
			t.Errorf("grafana_reader may read/write %s: %s", what, q)
			continue
		}
		if msg := err.Error(); !strings.Contains(msg, "permission denied") && !strings.Contains(msg, "read-only transaction") {
			t.Errorf("%s: expected a permission error, got %v", what, err)
		}
	}
}
