package autoactions

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/debpalash/OpenGTM/apps/backend-go/internal/entities"
	"github.com/debpalash/OpenGTM/apps/backend-go/internal/sourcewb"
	"github.com/debpalash/OpenGTM/apps/backend-go/internal/tenancy"
)

// BuildBuyingCommittee turns one qualified company row into named people in one
// existing person workbook. Intel evidence remains explicitly company-level.
// The discovery provider supplies only a person's role/profile evidence.
func BuildBuyingCommittee(ctx context.Context, d Deps, ws, sourceWB, sourceRow string, cfg, account map[string]any) Result {
	if d.Pool == nil || d.People == nil {
		return failed("People discovery is unavailable")
	}
	target, _ := cfg["target_workbook_id"].(string)
	titles := stringList(cfg["titles"])
	if target == "" || target == sourceWB || len(titles) == 0 {
		return failed("Select an existing contacts workbook and at least one role")
	}
	maxPeople, peopleOK := positiveInt(cfg["max_people"])
	maxSearches, searchesOK := positiveInt(cfg["max_searches"])
	if !peopleOK || !searchesOK {
		return failed("Set positive people and search limits")
	}
	company := firstText(account, "company", "Company", "company_name")
	website := firstText(account, "website", "Website", "domain")
	if company == "" {
		return failed("The company row has no company name")
	}
	key := accountKey(company, website)
	if key == "" {
		return failed("The company row has no usable identity")
	}
	qualified := qualifiedAccount(account, stringList(cfg["priority_topics"]))
	roleKey := roleSetKey(titles)
	var existing int
	err := tenancy.InWorkspace(ctx, d.Pool, ws, func(tx pgx.Tx) error {
		var kind string
		if err := tx.QueryRow(ctx, `SELECT coalesce(record_type,'') FROM workbooks WHERE id=$1 AND workspace_id=$2`, target, ws).Scan(&kind); err != nil {
			return err
		}
		if kind == "company" {
			return errors.New("the destination is a company workbook")
		}
		return tx.QueryRow(ctx, `SELECT count(*) FROM workbook_rows WHERE workbook_id=$1 AND workspace_id=$2 AND data->>'committee_account_key'=$3 AND data->>'committee_role_key'=$4`, target, ws, key, roleKey).Scan(&existing)
	})
	if err != nil {
		return failed("Cannot read the contacts workbook: " + err.Error())
	}
	if !qualified && existing == 0 {
		return Result{Status: "skipped", SkipReason: "not_qualified", Summary: "Account does not meet the Intent score and topic rule"}
	}
	// A score/topic update refreshes the company evidence without paying for
	// another people search. A new role set is searched once on its first run.
	var found []sourcewb.Person
	if qualified && existing == 0 {
		res, err := d.People.FindPeopleByTitles(ctx, sourcewb.PeopleQuery{Company: company, Titles: titles,
			MaxPeople: maxPeople, MaxSearches: maxSearches, Workspace: ws})
		if err != nil {
			return failed("People discovery failed: " + err.Error())
		}
		if res.SearchFailures > 0 && len(res.People) == 0 {
			return failed("People discovery returned no people after search failures")
		}
		found = res.People
	}
	added, updated := 0, 0
	err = tenancy.InWorkspace(ctx, d.Pool, ws, func(tx pgx.Tx) error {
		// Serialize the same account and destination across concurrent rules.
		lockKey := ws + ":" + target + ":" + key
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`, lockKey); err != nil {
			return err
		}
		var kind string
		if err := tx.QueryRow(ctx, `SELECT coalesce(record_type,'') FROM workbooks WHERE id=$1 AND workspace_id=$2 FOR UPDATE`, target, ws).Scan(&kind); err != nil {
			return err
		}
		if kind == "company" {
			return errors.New("the destination is a company workbook")
		}
		if err := ensureCommitteeColumns(ctx, tx, ws, target); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT id,coalesce(data,'{}'::json)::text,coalesce(canonical_entity_id,'') FROM workbook_rows WHERE workbook_id=$1 AND workspace_id=$2 AND (data->>'committee_account_key'=$3 OR lower(coalesce(data->>'company',''))=lower($4)) FOR UPDATE`, target, ws, key, company)
		if err != nil {
			return err
		}
		type personRow struct {
			id       int32
			data     map[string]any
			identity string
		}
		var current []personRow
		for rows.Next() {
			var r personRow
			var raw string
			if err := rows.Scan(&r.id, &raw, &r.identity); err != nil {
				rows.Close()
				return err
			}
			if err := json.Unmarshal([]byte(raw), &r.data); err != nil {
				rows.Close()
				return err
			}
			current = append(current, r)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
		var pos int32
		if err := tx.QueryRow(ctx, `SELECT coalesce(max(position),-1) FROM workbook_rows WHERE workbook_id=$1 AND workspace_id=$2`, target, ws).Scan(&pos); err != nil {
			return err
		}
		seen := map[string]bool{}
		for _, r := range current {
			if r.data["committee_account_key"] != key || r.data["committee_role_key"] != roleKey {
				continue
			}
			patchAccountEvidence(r.data, account, company, website, key, roleKey, sourceWB, sourceRow, qualified)
			if err := updateCommitteeRow(ctx, tx, ws, target, r.id, r.data); err != nil {
				return err
			}
			seen[r.identity] = true
			updated++
		}
		var addedIDs []int64
		seenDiscovered := map[string]bool{}
		for _, p := range found {
			name := strings.TrimSpace(p.Name)
			if name == "" {
				continue
			}
			identity := sourcewb.PersonIdentity(name, company, p.LinkedIn)
			personKey := entities.LinkedInKey(p.LinkedIn)
			if personKey == "" {
				personKey = "name:" + strings.ToLower(strings.Join(strings.Fields(name), " "))
			}
			if seenDiscovered[personKey] {
				continue
			}
			seenDiscovered[personKey] = true
			if seen[identity] {
				continue
			}
			seen[identity] = true
			match := -1
			for i, r := range current {
				if r.identity == identity || (entities.LinkedInKey(firstText(r.data, "linkedin_url")) != "" && entities.LinkedInKey(firstText(r.data, "linkedin_url")) == entities.LinkedInKey(p.LinkedIn)) || (strings.EqualFold(firstText(r.data, "contact_person", "full_name"), name) && strings.EqualFold(firstText(r.data, "company"), company)) {
					match = i
					break
				}
			}
			var data map[string]any
			if match >= 0 {
				data = current[match].data
			} else {
				data = map[string]any{}
			}
			patchAccountEvidence(data, account, company, website, key, roleKey, sourceWB, sourceRow, qualified)
			fillIfBlank(data, "contact_person", name)
			fillIfBlank(data, "full_name", name)
			parts := strings.Fields(name)
			if len(parts) > 0 {
				fillIfBlank(data, "first_name", parts[0])
				fillIfBlank(data, "last_name", parts[len(parts)-1])
			}
			fillIfBlank(data, "contact_title", strings.TrimSpace(p.Title))
			fillIfBlank(data, "title", strings.TrimSpace(p.Title))
			fillIfBlank(data, "job_title", strings.TrimSpace(p.Title))
			fillIfBlank(data, "linkedin_url", strings.TrimSpace(p.LinkedIn))
			roleEvidence := strings.TrimSpace(p.EvidenceURL)
			if roleEvidence == "" {
				roleEvidence = strings.TrimSpace(p.LinkedIn)
			}
			fillIfBlank(data, "person_role_evidence_url", roleEvidence)
			if title := strings.TrimSpace(p.Title); title != "" {
				fillIfBlank(data, "relevance", "Role match: "+title+". Company-level Intent evidence is in the Intel columns.")
			}
			if match >= 0 {
				if err := updateCommitteeRow(ctx, tx, ws, target, current[match].id, data); err != nil {
					return err
				}
				updated++
				continue
			}
			evidence := p.EvidenceURL
			if evidence == "" {
				evidence = p.LinkedIn
			}
			pid, _, err := entities.ResolvePerson(ctx, tx, ws, entities.PersonObservation{Name: name, Company: company, CompanyDomain: website, Title: p.Title, LinkedInURL: p.LinkedIn, EvidenceURL: evidence, Source: sourcewb.PersonSource, LegacyIDs: []string{identity}})
			if err != nil {
				return err
			}
			data["canonical_person_id"] = pid
			raw, err := json.Marshal(data)
			if err != nil {
				return err
			}
			var id int64
			pos++
			if err := tx.QueryRow(ctx, `INSERT INTO workbook_rows(workbook_id,workspace_id,position,data,enrichments,canonical_entity_id,person_entity_id,corroboration_count) VALUES($1,$2,$3,$4::json,'{}'::json,$5,$6,1) RETURNING id`, target, ws, pos, raw, identity, pid).Scan(&id); err != nil {
				return err
			}
			addedIDs = append(addedIDs, id)
			added++
		}
		if added > 0 {
			if _, err := tx.Exec(ctx, `UPDATE workbooks SET total_rows=(SELECT count(*) FROM workbook_rows WHERE workbook_id=$1 AND workspace_id=$2),updated_at=now() WHERE id=$1 AND workspace_id=$2`, target, ws); err != nil {
				return err
			}
			if d.Hook != nil {
				_, _ = d.Hook.RowsAdded(ctx, tx, ws, target, addedIDs)
			}
		}
		return nil
	})
	if err != nil {
		return failed("Cannot update the contacts workbook: " + err.Error())
	}
	if !qualified {
		return Result{Status: "success", Summary: fmt.Sprintf("%d existing contacts marked no longer qualified", updated)}
	}
	return Result{Status: "success", Summary: fmt.Sprintf("%d contacts added, %d refreshed in the existing workbook", added, updated)}
}

func ensureCommitteeColumns(ctx context.Context, tx pgx.Tx, ws, target string) error {
	var raw []byte
	if err := tx.QueryRow(ctx, `SELECT coalesce(columns_config,'[]'::json)::text FROM workbooks WHERE id=$1 AND workspace_id=$2`, target, ws).Scan(&raw); err != nil {
		return err
	}
	var cols []map[string]any
	if err := json.Unmarshal(raw, &cols); err != nil {
		return err
	}
	seen := map[string]bool{}
	for _, col := range cols {
		if id, ok := col["id"].(string); ok {
			seen[id] = true
		}
	}
	fields := [][2]string{
		{"intel_score", "Intel Intent score"}, {"intel_topics", "Intel topics"},
		{"intel_operational_segment", "Operational segment"}, {"intel_icp_band", "ICP band"},
		{"intel_employee_range", "Intel employee range"},
		{"intel_last_signal", "Last Intent signal"}, {"intel_account_id", "Intel account ID"},
		{"intel_lead_source", "Lead source"}, {"intel_competitor", "Competitor"},
		{"intel_evidence_items", "Company Intent evidence"}, {"intel_evidence_scope", "Evidence scope"},
		{"intel_qualification_status", "Intel qualification"},
		{"person_role_evidence_url", "Person role evidence"}, {"linkedin_url", "LinkedIn profile"},
	}
	changed := false
	for _, field := range fields {
		if seen[field[0]] {
			continue
		}
		cols = append(cols, map[string]any{"id": field[0], "name": field[1], "type": "lead_field", "lead_field": field[0], "target_field": field[0]})
		changed = true
	}
	if !changed {
		return nil
	}
	encoded, err := json.Marshal(cols)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `UPDATE workbooks SET columns_config=$1::json,updated_at=now() WHERE id=$2 AND workspace_id=$3`, encoded, target, ws)
	return err
}

func updateCommitteeRow(ctx context.Context, tx pgx.Tx, ws, wb string, id int32, data map[string]any) error {
	raw, err := json.Marshal(data)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `UPDATE workbook_rows SET data=$1::json,updated_at=now() WHERE id=$2 AND workbook_id=$3 AND workspace_id=$4`, raw, id, wb, ws)
	return err
}

func patchAccountEvidence(data, account map[string]any, company, website, key, roleKey, sourceWB, sourceRow string, qualified bool) {
	data["company"] = company
	if website != "" {
		data["website"] = website
	}
	data["committee_account_key"] = key
	data["committee_role_key"] = roleKey
	data["source_account"] = company
	data["intel_source_workbook_id"] = sourceWB
	data["intel_source_row_id"] = sourceRow
	data["intel_evidence_scope"] = "Company-level Intent signals; no claim that this person researched these topics"
	if qualified {
		data["intel_qualification_status"] = "Qualified"
	} else {
		data["intel_qualification_status"] = "No longer qualified"
	}
	for target, aliases := range map[string][]string{
		"intel_score": {"score", "Score"}, "intel_topics": {"intel_topics", "Intel topics"},
		"intel_operational_segment": {"operational_segment", "Operational segment"},
		"intel_icp_band":            {"icp_band", "ICP band"},
		"intel_employee_range":      {"intel_employee_range", "Intel employee range"},
		"intel_last_signal":         {"last_signal", "Last Signal", "latest_provider_activity"},
		"intel_account_id":          {"Intel Account ID", "intel_account_id"},
		"intel_lead_source":         {"source", "Lead Source", "lead_source"},
		"intel_competitor":          {"competitor", "Competitor", "competitor_name"},
		"intel_evidence_items":      {"evidence_items", "Evidence items"},
	} {
		found := false
		for _, alias := range aliases {
			if v, ok := account[alias]; ok {
				data[target] = v
				found = true
				break
			}
		}
		if !found {
			data[target] = nil
		}
	}
}

func fillIfBlank(data map[string]any, key, value string) {
	if value == "" {
		return
	}
	if old, ok := data[key]; !ok || old == nil || old == "" {
		data[key] = value
	}
}

func stringList(v any) []string {
	var raw []string
	switch t := v.(type) {
	case []any:
		for _, e := range t {
			if s, ok := e.(string); ok {
				raw = append(raw, s)
			}
		}
	case []string:
		raw = t
	case string:
		raw = strings.FieldsFunc(t, func(r rune) bool { return r == ',' || r == '\n' || r == ';' })
	}
	seen := map[string]bool{}
	var out []string
	for _, s := range raw {
		s = strings.TrimSpace(s)
		k := strings.ToLower(s)
		if s != "" && !seen[k] {
			out = append(out, s)
			seen[k] = true
		}
	}
	return out
}

func firstText(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if s, ok := m[k].(string); ok && strings.TrimSpace(s) != "" {
			return strings.TrimSpace(s)
		}
	}
	return ""
}

func positiveInt(v any) (int, bool) {
	s := fmt.Sprint(v)
	n, err := strconv.Atoi(s)
	return n, err == nil && n > 0
}

func accountKey(company, website string) string {
	w := strings.TrimSpace(website)
	if w != "" {
		if !strings.Contains(w, "://") {
			w = "https://" + w
		}
		if u, err := url.Parse(w); err == nil && u.Hostname() != "" {
			return "domain:" + strings.TrimPrefix(strings.ToLower(u.Hostname()), "www.")
		}
	}
	return "company:" + strings.Join(strings.Fields(strings.ToLower(company)), " ")
}

func roleSetKey(titles []string) string {
	var norm []string
	for _, t := range titles {
		norm = append(norm, strings.ToLower(strings.TrimSpace(t)))
	}
	// Title order matters to the discovery provider, so preserve it in the key.
	sum := sha256.Sum256([]byte(strings.Join(norm, "\x00")))
	return hex.EncodeToString(sum[:8])
}

func qualifiedAccount(account map[string]any, priority []string) bool {
	var score float64
	for _, key := range []string{"score", "Score"} {
		if v, ok := account[key]; ok {
			score, _ = strconv.ParseFloat(fmt.Sprint(v), 64)
			break
		}
	}
	if score < 50 {
		return false
	}
	var topics []string
	for _, key := range []string{"intel_topics", "Intel topics"} {
		if v, ok := account[key]; ok {
			topics = stringList(v)
			break
		}
	}
	if len(topics) >= 2 {
		return true
	}
	for _, topic := range topics {
		lower := strings.ToLower(topic)
		if strings.Contains(lower, "ipaas") || strings.Contains(lower, "integration platform as a service") {
			return true
		}
		for _, p := range priority {
			if strings.Contains(lower, strings.ToLower(p)) {
				return true
			}
		}
	}
	return false
}
