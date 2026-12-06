//go:build integration

package autoactions

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/debpalash/OpenGTM/apps/backend-go/internal/sourcewb"
	"github.com/debpalash/OpenGTM/apps/backend-go/internal/tenancy"
	"github.com/debpalash/OpenGTM/apps/backend-go/internal/testpg"
)

type committeeFinder struct{ calls int }

func (f *committeeFinder) FindPeopleByTitles(_ context.Context, _ sourcewb.PeopleQuery) (sourcewb.PeopleResult, error) {
	f.calls++
	return sourcewb.PeopleResult{People: []sourcewb.Person{{Name: "Alex Rivera", Title: "Chief Information Officer", LinkedIn: "https://www.linkedin.com/in/alex-rivera-test", EvidenceURL: "https://www.linkedin.com/in/alex-rivera-test"}}, SearchesUsed: 1}, nil
}

func TestBuyingCommitteeReusesWorkbookAndRefreshesEvidence(t *testing.T) {
	ctx := context.Background()
	const ws, target = "ws-buying-committee-test", "wb-buying-committee-test"
	pool := testpg.NewAppPool(t, 4)
	reset := func() {
		_ = tenancy.InWorkspace(ctx, pool, ws, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `DELETE FROM workbook_rows WHERE workbook_id=$1 AND workspace_id=$2`, target, ws); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, `DELETE FROM workbooks WHERE id=$1 AND workspace_id=$2`, target, ws)
			return err
		})
	}
	reset()
	t.Cleanup(reset)
	if err := tenancy.InWorkspace(ctx, pool, ws, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO workbooks(id,workspace_id,name,status,source_type,columns_config,total_rows,record_type) VALUES($1,$2,'Intent contacts','draft','records','[]'::json,0,'person')`, target, ws)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	finder := &committeeFinder{}
	d := Deps{Pool: pool, People: finder}
	cfg := map[string]any{"target_workbook_id": target, "titles": []any{"CIO"}, "priority_topics": []any{"Celigo"}, "max_people": json.Number("2"), "max_searches": json.Number("2")}
	account := map[string]any{"company": "Committee Example", "website": "committee-example.test", "score": 55, "intel_topics": "Celigo", "operational_segment": "Mid-market"}
	for _, score := range []int{55, 60, 40} {
		account["score"] = score
		res := BuildBuyingCommittee(ctx, d, ws, "wb-intent-source", "17", cfg, account)
		if res.Status != "success" {
			t.Fatalf("score %d: %+v", score, res)
		}
	}
	if finder.calls != 1 {
		t.Fatalf("people finder called %d times, want once", finder.calls)
	}
	if err := tenancy.InWorkspace(ctx, pool, ws, func(tx pgx.Tx) error {
		var count int
		var raw, columns []byte
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM workbook_rows WHERE workbook_id=$1 AND workspace_id=$2`, target, ws).Scan(&count); err != nil {
			return err
		}
		if count != 1 {
			t.Errorf("got %d contacts, want one", count)
		}
		if err := tx.QueryRow(ctx, `SELECT data::text FROM workbook_rows WHERE workbook_id=$1 AND workspace_id=$2`, target, ws).Scan(&raw); err != nil {
			return err
		}
		var row map[string]any
		if err := json.Unmarshal(raw, &row); err != nil {
			return err
		}
		if row["intel_score"] != float64(40) || row["intel_qualification_status"] != "No longer qualified" || row["job_title"] != "Chief Information Officer" {
			t.Errorf("unexpected contact evidence: %+v", row)
		}
		if err := tx.QueryRow(ctx, `SELECT columns_config::text FROM workbooks WHERE id=$1 AND workspace_id=$2`, target, ws).Scan(&columns); err != nil {
			return err
		}
		var cols []map[string]any
		if err := json.Unmarshal(columns, &cols); err != nil {
			return err
		}
		if len(cols) < 10 {
			t.Errorf("expected visible Intel evidence columns, got %d", len(cols))
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
