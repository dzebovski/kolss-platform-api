package crmapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/dzebovski/kolss-platform-api/internal/storage"
)

// finTestEnv runs finance handlers against a disposable database with all migrations applied
// (KOLSS_TEST_DATABASE_URL; never production). Rows created by the test users are removed after.
type finTestEnv struct {
	t       *testing.T
	pool    *pgxpool.Pool
	server  *Server
	owner   Actor
	manager Actor
	basic   Actor
	none    Actor
	office  uuid.UUID
	acc     map[string]uuid.UUID
	cat     map[string]uuid.UUID
	person  map[string]uuid.UUID
}

func newFinTestEnv(t *testing.T) *finTestEnv {
	t.Helper()
	dsn := os.Getenv("KOLSS_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("KOLSS_TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	env := &finTestEnv{t: t, pool: pool, server: New(Options{Pool: pool, Storage: finFakeStorage{}}),
		acc: map[string]uuid.UUID{}, cat: map[string]uuid.UUID{}, person: map[string]uuid.UUID{}}
	if err := pool.QueryRow(ctx, `select office_id from public.fin_settings limit 1`).Scan(&env.office); err != nil {
		t.Fatal("finance office fixture:", err)
	}
	users := []uuid.UUID{}
	newUser := func(name, role, finRole string) Actor {
		id := uuid.New()
		users = append(users, id)
		mustExec(t, pool, `insert into auth.users (id, email) values ($1, $2)`, id, id.String()+"@test.local")
		mustExec(t, pool, `insert into public.profiles (id, display_name) values ($1, $2) on conflict (id) do update set display_name = excluded.display_name`, id, name)
		if finRole != "" {
			mustExec(t, pool, `insert into public.fin_members (profile_id, role) values ($1, $2)`, id, finRole)
		}
		return Actor{ID: id, Role: role, IsActive: true, DisplayName: &name, OfficeIDs: map[uuid.UUID]struct{}{}}
	}
	env.owner = newUser("Fin Owner", "super_admin", "")
	env.manager = newUser("Fin Manager", "office_member", "manager")
	env.basic = newUser("Fin Basic", "office_member", "basic")
	env.none = newUser("Fin None", "office_member", "")
	t.Cleanup(func() {
		mustExec(t, pool, `update public.fin_bank_lines set entry_id = null where import_id in (select id from public.fin_bank_imports where imported_by = any($1::uuid[]))`, users)
		mustExec(t, pool, `update public.fin_entries set bank_line_id = null where created_by = any($1::uuid[])`, users)
		mustExec(t, pool, `delete from public.fin_bank_imports where imported_by = any($1::uuid[])`, users)
		mustExec(t, pool, `delete from public.fin_cash_counts where counted_by = any($1::uuid[])`, users)
		mustExec(t, pool, `delete from public.fin_files where uploaded_by = any($1::uuid[])`, users)
		mustExec(t, pool, `delete from public.fin_entries where created_by = any($1::uuid[])`, users)
		mustExec(t, pool, `delete from public.fin_projects where created_by = any($1::uuid[])`, users)
		mustExec(t, pool, `delete from public.fin_month_closes where closed_by = any($1::uuid[]) or reopened_by = any($1::uuid[])`, users)
		mustExec(t, pool, `delete from public.fin_access_log where profile_id = any($1::uuid[])`, users)
		mustExec(t, pool, `update public.fin_settings set updated_by = null where updated_by = any($1::uuid[])`, users)
		mustExec(t, pool, `delete from public.api_idempotency_keys where actor_id = any($1::uuid[])`, users)
		mustExec(t, pool, `delete from public.profiles where id = any($1::uuid[])`, users)
		mustExec(t, pool, `delete from auth.users where id = any($1::uuid[])`, users)
	})
	rows, err := pool.Query(ctx, `select code, id from public.fin_accounts where office_id = $1 and code is not null`, env.office)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var code string
		var id uuid.UUID
		_ = rows.Scan(&code, &id)
		env.acc[code] = id
	}
	rows.Close()
	rows, _ = pool.Query(ctx, `select code, id from public.fin_categories where office_id = $1`, env.office)
	for rows.Next() {
		var code string
		var id uuid.UUID
		_ = rows.Scan(&code, &id)
		env.cat[code] = id
	}
	rows.Close()
	rows, _ = pool.Query(ctx, `select name, id from public.fin_people where office_id = $1 and kind = 'owner_person'`, env.office)
	for rows.Next() {
		var name string
		var id uuid.UUID
		_ = rows.Scan(&name, &id)
		env.person[name] = id
	}
	rows.Close()
	return env
}

func (env *finTestEnv) call(actor Actor, handler http.HandlerFunc, method, target string, path map[string]string, body any) (int, map[string]any) {
	env.t.Helper()
	var reader *strings.Reader
	switch b := body.(type) {
	case nil:
		reader = strings.NewReader("")
	case string:
		reader = strings.NewReader(b)
	default:
		raw, _ := json.Marshal(b)
		reader = strings.NewReader(string(raw))
	}
	req := httptest.NewRequest(method, target, reader)
	for k, v := range path {
		req.SetPathValue(k, v)
	}
	req.Header.Set("Idempotency-Key", uuid.NewString())
	req = req.WithContext(context.WithValue(req.Context(), contextKey{}, actor))
	rec := httptest.NewRecorder()
	handler(rec, req)
	out := map[string]any{}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

func (env *finTestEnv) balance(code string) float64 {
	env.t.Helper()
	var v float64
	if err := env.pool.QueryRow(context.Background(), `select balance_pln::float8 from public.fin_balances($1, current_date + 3650) where code = $2`,
		env.office, code).Scan(&v); err != nil {
		env.t.Fatal(err)
	}
	return v
}

func (env *finTestEnv) create(actor Actor, body map[string]any) (int, map[string]any) {
	return env.call(actor, env.server.handleFinCreateEntry, http.MethodPost, "/v1/finance/entries", nil, body)
}

func finEntryOf(t *testing.T, out map[string]any) (string, float64) {
	t.Helper()
	entry, ok := out["entry"].(map[string]any)
	if !ok {
		t.Fatalf("no entry in %v", out)
	}
	return entry["id"].(string), entry["version"].(float64)
}

func TestFinanceEntriesDB(t *testing.T) {
	env := newFinTestEnv(t)
	day := time.Now().AddDate(0, 0, -1).Format("2006-01-02")

	t.Run("no access without a finance role", func(t *testing.T) {
		if code, out := env.call(env.none, env.server.handleFinOverview, http.MethodGet, "/v1/finance/overview", nil, nil); code != 403 || out["code"] != finErrForbidden {
			t.Fatalf("got %d %v", code, out)
		}
	})

	cash0, bank0 := env.balance("cash"), env.balance("bank")
	var basicEntry string
	var basicVersion float64
	t.Run("basic adds a cash expense", func(t *testing.T) {
		code, out := env.create(env.basic, map[string]any{"type": "expense", "occurredOn": day, "amount": 500,
			"fromAccountId": env.acc["cash"], "categoryId": env.cat["fuel"], "comment": "fuel for the van"})
		if code != 201 {
			t.Fatalf("got %d %v", code, out)
		}
		basicEntry, basicVersion = finEntryOf(t, out)
		if got := env.balance("cash"); got != cash0-500 {
			t.Fatalf("cash %v, want %v", got, cash0-500)
		}
		if len(out["balances"].([]any)) < 3 {
			t.Fatalf("balances missing: %v", out["balances"])
		}
	})

	t.Run("owner Banaszek needs Paid by and counts as a contribution", func(t *testing.T) {
		code, out := env.create(env.basic, map[string]any{"type": "expense", "occurredOn": day, "amount": 2300,
			"fromAccountId": env.acc["owner_banaszek"], "categoryId": env.cat["exhibition"]})
		if code != 400 || out["code"] != finErrValidation {
			t.Fatalf("got %d %v", code, out)
		}
		from := time.Now().AddDate(0, 0, -2)
		before, _ := finOwners(context.Background(), env.pool, env.office, from, time.Now(), false)
		code, out = env.create(env.basic, map[string]any{"type": "expense", "occurredOn": day, "amount": 2300,
			"fromAccountId": env.acc["owner_banaszek"], "categoryId": env.cat["exhibition"], "personId": env.person["Norbert"]})
		if code != 201 {
			t.Fatalf("got %d %v", code, out)
		}
		after, _ := finOwners(context.Background(), env.pool, env.office, from, time.Now(), false)
		if after.Banaszek-before.Banaszek != 2300 {
			t.Fatalf("Banaszek contribution %v → %v", before.Banaszek, after.Banaszek)
		}
	})

	t.Run("contribution and EUR transfer", func(t *testing.T) {
		code, out := env.create(env.manager, map[string]any{"type": "contribution", "occurredOn": day, "amount": 5000,
			"fromAccountId": env.acc["owner_nick"], "toAccountId": env.acc["bank"]})
		if code != 201 {
			t.Fatalf("got %d %v", code, out)
		}
		code, out = env.create(env.manager, map[string]any{"type": "transfer", "occurredOn": day, "amount": 100, "currency": "EUR",
			"fromAccountId": env.acc["bank"], "toAccountId": env.acc["cash"]})
		if code != 201 {
			t.Fatalf("got %d %v", code, out)
		}
		entry := out["entry"].(map[string]any)
		if entry["amountPln"].(float64) != 444 || entry["rate"].(float64) != 4.44 {
			t.Fatalf("EUR entry %v", entry)
		}
		if got := env.balance("bank"); got != bank0+5000-444 {
			t.Fatalf("bank %v, want %v", got, bank0+5000-444)
		}
	})

	path := map[string]string{"entryId": basicEntry}
	target := "/v1/finance/entries/" + basicEntry
	t.Run("basic edits own entry, version conflict, manager verifies, basic locked out", func(t *testing.T) {
		code, out := env.call(env.basic, env.server.handleFinUpdateEntry, http.MethodPatch, target, path, map[string]any{"amount": 450, "version": basicVersion})
		if code != 200 {
			t.Fatalf("got %d %v", code, out)
		}
		_, v2 := finEntryOf(t, out)
		code, out = env.call(env.basic, env.server.handleFinUpdateEntry, http.MethodPatch, target, path, map[string]any{"amount": 400, "version": basicVersion})
		if code != 409 || out["code"] != finErrVersion {
			t.Fatalf("stale version: %d %v", code, out)
		}
		code, out = env.call(env.basic, env.server.handleFinBulkEntries, http.MethodPost, "/v1/finance/entries/bulk", nil, map[string]any{"ids": []string{basicEntry}, "action": "verify"})
		if code != 403 {
			t.Fatalf("basic bulk: %d %v", code, out)
		}
		code, out = env.call(env.manager, env.server.handleFinBulkEntries, http.MethodPost, "/v1/finance/entries/bulk", nil, map[string]any{"ids": []string{basicEntry}, "action": "verify"})
		if code != 200 || out["updated"].(float64) != 1 {
			t.Fatalf("verify: %d %v", code, out)
		}
		code, out = env.call(env.basic, env.server.handleFinUpdateEntry, http.MethodPatch, target, path, map[string]any{"amount": 400, "version": v2 + 1})
		if code != 403 {
			t.Fatalf("basic edits verified entry: %d %v", code, out)
		}
		code, out = env.call(env.basic, env.server.handleFinGetEntry, http.MethodGet, target, path, nil)
		if code != 200 || len(out["history"].([]any)) != 3 {
			t.Fatalf("detail: %d %v", code, out)
		}
		perms := out["permissions"].(map[string]any)
		if perms["canEdit"] != false || perms["canVerify"] != false {
			t.Fatalf("basic permissions on a verified entry: %v", perms)
		}
	})

	t.Run("soft delete is excluded from balances and listed as deleted", func(t *testing.T) {
		before := env.balance("cash")
		code, out := env.call(env.manager, env.server.handleFinDeleteEntry, http.MethodDelete, target, path, nil)
		if code != 200 {
			t.Fatalf("delete: %d %v", code, out)
		}
		if got := env.balance("cash"); got != before+450 {
			t.Fatalf("cash after delete %v, want %v", got, before+450)
		}
		code, out = env.call(env.manager, env.server.handleFinListEntries, http.MethodGet, "/v1/finance/entries?status=deleted&q=van", nil, nil)
		if code != 200 || len(out["items"].([]any)) != 1 {
			t.Fatalf("deleted list: %d %v", code, out)
		}
	})

	t.Run("closed month: 409 for manager, owner may write", func(t *testing.T) {
		mustExec(t, env.pool, `insert into public.fin_month_closes (office_id, month, closed_by, closed_at) values ($1, '2020-01-01', $2, now())
			on conflict (office_id, month) do update set closed_at = now(), closed_by = excluded.closed_by, reopened_at = null`, env.office, env.manager.ID)
		body := map[string]any{"type": "transfer", "occurredOn": "2020-01-15", "amount": 10, "fromAccountId": env.acc["bank"], "toAccountId": env.acc["cash"]}
		if code, out := env.create(env.manager, body); code != 409 || out["code"] != finErrMonthClosed {
			t.Fatalf("manager: %d %v", code, out)
		}
		if code, out := env.create(env.owner, body); code != 201 {
			t.Fatalf("owner: %d %v", code, out)
		}
	})

	t.Run("me flags", func(t *testing.T) {
		for _, c := range []struct {
			actor  Actor
			view   bool
			manage bool
		}{{env.basic, true, false}, {env.manager, true, true}, {env.owner, true, true}, {env.none, false, false}} {
			role, err := finRoleFor(context.Background(), env.pool, c.actor)
			if err != nil || (role != "") != c.view || (role == finRoleOwner || role == finRoleManager) != c.manage {
				t.Fatalf("%v: role %q %v", c.actor.DisplayName, role, err)
			}
		}
	})

	t.Run("overview and list totals", func(t *testing.T) {
		code, out := env.call(env.basic, env.server.handleFinOverview, http.MethodGet, "/v1/finance/overview", nil, nil)
		if code != 200 || out["balances"] == nil || out["recent"] == nil {
			t.Fatalf("overview: %d %v", code, out)
		}
		code, out = env.call(env.basic, env.server.handleFinLookups, http.MethodGet, "/v1/finance/lookups", nil, nil)
		if code != 200 || out["role"] != "basic" || out["eurRate"].(float64) != 4.44 || len(out["templates"].([]any)) == 0 {
			t.Fatalf("lookups: %d %v", code, out)
		}
	})
}

// finFakeStorage pretends every upload succeeded; finFakeObjects holds the bytes GetObject returns.
type finFakeStorage struct{}

var finFakeObjects = map[string][]byte{}

func (finFakeStorage) PresignGet(_ context.Context, in storage.PresignGetInput) (storage.PresignGetResult, error) {
	return storage.PresignGetResult{URL: "https://storage.test/" + in.Key, ExpiresAt: time.Now().Add(in.Expires)}, nil
}

func (finFakeStorage) PresignPut(_ context.Context, in storage.PresignPutInput) (storage.PresignPutResult, error) {
	return storage.PresignPutResult{URL: "https://storage.test/" + in.Key, Method: "PUT", Headers: map[string]string{"Content-Type": in.ContentType}, ExpiresAt: time.Now().Add(time.Minute)}, nil
}

func (finFakeStorage) HeadObject(_ context.Context, in storage.HeadObjectInput) (storage.HeadObjectResult, error) {
	if data, ok := finFakeObjects[in.Key]; ok {
		return storage.HeadObjectResult{SizeBytes: int64(len(data))}, nil
	}
	return storage.HeadObjectResult{SizeBytes: 1000}, nil
}

func (finFakeStorage) GetObject(_ context.Context, in storage.HeadObjectInput, _ int64) ([]byte, error) {
	if data, ok := finFakeObjects[in.Key]; ok {
		return data, nil
	}
	return nil, storage.ErrNotConfigured
}

func TestFinanceProjectsDB(t *testing.T) {
	env := newFinTestEnv(t)
	day := time.Now().AddDate(0, 0, -1).Format("2006-01-02")
	if code, _ := env.call(env.basic, env.server.handleFinCreateProject, http.MethodPost, "/v1/finance/projects", nil, map[string]any{"name": "X", "contractValue": 1}); code != 403 {
		t.Fatalf("basic creates a project: %d", code)
	}
	code, out := env.call(env.manager, env.server.handleFinCreateProject, http.MethodPost, "/v1/finance/projects", nil, map[string]any{
		"name": "Kitchen Wilanów", "contractValue": 42000, "lines": []map[string]any{{"name": "Production", "planned": 24000}, {"name": "Transport", "planned": 1200}}})
	if code != 201 {
		t.Fatalf("create: %d %v", code, out)
	}
	project := out["project"].(map[string]any)
	pid := project["id"].(string)
	lines := out["lines"].([]any)
	transport := lines[1].(map[string]any)["id"].(string)
	if project["expectedMarginPln"].(float64) != 16800 {
		t.Fatalf("expected margin %v", project["expectedMarginPln"])
	}
	if code, out := env.create(env.basic, map[string]any{"type": "income", "occurredOn": day, "amount": 18000, "toAccountId": env.acc["bank"], "projectId": pid}); code != 201 {
		t.Fatalf("income: %d %v", code, out)
	}
	if code, out := env.create(env.basic, map[string]any{"type": "expense", "occurredOn": day, "amount": 1300, "fromAccountId": env.acc["bank"],
		"categoryId": env.cat["transport"], "projectId": pid, "projectLineId": transport}); code != 201 {
		t.Fatalf("expense: %d %v", code, out)
	}
	code, out = env.call(env.basic, env.server.handleFinGetProject, http.MethodGet, "/v1/finance/projects/"+pid, map[string]string{"projectId": pid}, nil)
	if code != 200 {
		t.Fatalf("get: %d %v", code, out)
	}
	p := out["project"].(map[string]any)
	line := out["lines"].([]any)[1].(map[string]any)
	if p["receivedPln"].(float64) != 18000 || p["spentPln"].(float64) != 1300 || line["actualPln"].(float64) != 1300 || line["overBudget"] != true || p["overBudget"] != true {
		t.Fatalf("totals: %v / %v", p, line)
	}
	// EUR line with its own rate and a comment: totals use planned × rate.
	code, out = env.call(env.manager, env.server.handleFinCreateProjectLine, http.MethodPost, "/v1/finance/projects/"+pid+"/lines",
		map[string]string{"projectId": pid}, map[string]any{"name": "Appliances", "planned": 1000, "currency": "EUR", "rate": 4.5, "comment": " from DE "})
	if code != 201 {
		t.Fatalf("eur line: %d %v", code, out)
	}
	eur := out["lines"].([]any)[2].(map[string]any)
	if eur["plannedPln"].(float64) != 4500 || eur["rate"].(float64) != 4.5 || eur["comment"] != "from DE" ||
		out["project"].(map[string]any)["expectedMarginPln"].(float64) != 12300 {
		t.Fatalf("eur line totals: %v / %v", eur, out["project"])
	}
	eurID := eur["id"].(string)
	code, out = env.call(env.manager, env.server.handleFinUpdateProjectLine, http.MethodPatch, "/v1/finance/projects/"+pid+"/lines/"+eurID,
		map[string]string{"projectId": pid, "lineId": eurID}, map[string]any{"currency": "PLN", "comment": ""})
	eur = out["lines"].([]any)[2].(map[string]any)
	if code != 200 || eur["rate"].(float64) != 1 || eur["plannedPln"].(float64) != 1000 || eur["comment"] != nil {
		t.Fatalf("eur → pln: %d %v", code, eur)
	}
}

func TestFinanceReportsDB(t *testing.T) {
	env := newFinTestEnv(t)
	mustExec(t, env.pool, `insert into public.fin_people (id, office_id, kind, name, monthly_rate) values ($1, $2, 'employee', 'Test Marta', 4800)`, uuid.New(), env.office)
	t.Cleanup(func() {
		mustExec(t, env.pool, `delete from public.fin_entries where person_id in (select id from public.fin_people where name = 'Test Marta')`)
		mustExec(t, env.pool, `delete from public.fin_people where name = 'Test Marta' and office_id = $1`, env.office)
	})
	var marta uuid.UUID
	_ = env.pool.QueryRow(context.Background(), `select id from public.fin_people where name = 'Test Marta'`).Scan(&marta)
	day := time.Now().AddDate(0, 0, -1).Format("2006-01-02")
	period := time.Now().Format("2006-01")
	if code, out := env.create(env.manager, map[string]any{"type": "expense", "occurredOn": day, "amount": 2000, "fromAccountId": env.acc["bank"],
		"categoryId": env.cat["salary"], "personId": marta, "forPeriod": period}); code != 201 {
		t.Fatalf("salary: %d %v", code, out)
	}
	for _, kind := range []string{"owners", "spending", "salaries", "projects", "cashflow"} {
		code, out := env.call(env.basic, env.server.handleFinReport, http.MethodGet, "/v1/finance/reports/"+kind, map[string]string{"kind": kind}, nil)
		if code != 200 {
			t.Fatalf("%s: %d %v", kind, code, out)
		}
		if kind == "salaries" {
			found := false
			for _, p := range out["periods"].([]any)[0].(map[string]any)["people"].([]any) {
				pp := p.(map[string]any)
				if pp["name"] == "Test Marta" && pp["status"] == "partly_paid" && pp["leftPln"].(float64) == 2800 {
					found = true
				}
			}
			if !found {
				t.Fatalf("salary row missing: %v", out)
			}
		}
	}
	req := httptest.NewRequest(http.MethodGet, "/v1/finance/reports/spending?format=csv", nil)
	req.SetPathValue("kind", "spending")
	req = req.WithContext(context.WithValue(req.Context(), contextKey{}, env.basic))
	rec := httptest.NewRecorder()
	env.server.handleFinReport(rec, req)
	if rec.Code != 200 || !strings.HasPrefix(rec.Header().Get("Content-Type"), "text/csv") || !strings.Contains(rec.Body.String(), "Salary") {
		t.Fatalf("csv: %d %s", rec.Code, rec.Body.String())
	}
}

func TestFinanceImportDB(t *testing.T) {
	env := newFinTestEnv(t)
	fileID := uuid.New()
	key := "test/" + fileID.String() + "/statement.csv"
	finFakeObjects[key] = []byte(ersteSample)
	mustExec(t, env.pool, `insert into public.fin_files (id, office_id, purpose, file_name, storage_path, mime_type, size_bytes, status, uploaded_by)
		values ($1, $2, 'import', 'statement.csv', $3, 'text/csv', 500, 'ready', $4)`, fileID, env.office, key, env.manager.ID)
	// A manual entry the bank line "ORLEN −186,40 on 8 Dec" should match.
	code, out := env.create(env.basic, map[string]any{"type": "expense", "occurredOn": "2026-12-08", "amount": 186.40,
		"fromAccountId": env.acc["bank"], "categoryId": env.cat["fuel"]})
	if code != 201 {
		t.Fatalf("manual: %d %v", code, out)
	}
	manualID, _ := finEntryOf(t, out)
	body := map[string]any{"fileId": fileID, "accountId": env.acc["bank"]}

	if code, _ := env.call(env.basic, env.server.handleFinImportPreview, http.MethodPost, "/v1/finance/imports/preview", nil, body); code != 403 {
		t.Fatalf("basic preview: %d", code)
	}
	code, out = env.call(env.manager, env.server.handleFinImportPreview, http.MethodPost, "/v1/finance/imports/preview", nil, body)
	if code != 200 {
		t.Fatalf("preview: %d %v", code, out)
	}
	totals := out["totals"].(map[string]any)
	if totals["lines"].(float64) != 3 || totals["matches"].(float64) != 1 || totals["duplicates"].(float64) != 0 {
		t.Fatalf("preview totals %v", totals)
	}
	if out["lines"].([]any)[0].(map[string]any)["matchEntryId"] != manualID {
		t.Fatalf("match %v", out["lines"])
	}
	code, out = env.call(env.manager, env.server.handleFinImportCommit, http.MethodPost, "/v1/finance/imports", nil, body)
	if code != 201 || out["imported"].(float64) != 2 || out["matched"].(float64) != 1 {
		t.Fatalf("commit: %d %v", code, out)
	}
	importID := out["import"].(map[string]any)["id"].(string)
	var needs int
	_ = env.pool.QueryRow(context.Background(), `select count(*) from public.fin_entries e join public.fin_bank_lines l on l.id = e.bank_line_id
		where l.import_id = $1 and e.status = 'needs_category' and e.source = 'bank'`, importID).Scan(&needs)
	if needs != 2 {
		t.Fatalf("needs_category entries %d", needs)
	}
	code, out = env.call(env.manager, env.server.handleFinImportPreview, http.MethodPost, "/v1/finance/imports/preview", nil, body)
	if code != 200 || out["totals"].(map[string]any)["duplicates"].(float64) != 3 {
		t.Fatalf("re-preview duplicates: %d %v", code, out["totals"])
	}
	code, out = env.call(env.manager, env.server.handleFinUndoImport, http.MethodPost, "/v1/finance/imports/"+importID+"/undo", map[string]string{"importId": importID}, nil)
	if code != 200 || out["deletedEntries"].(float64) != 2 {
		t.Fatalf("undo: %d %v", code, out)
	}
	code, out = env.call(env.manager, env.server.handleFinImportPreview, http.MethodPost, "/v1/finance/imports/preview", nil, body)
	if code != 200 || out["totals"].(map[string]any)["duplicates"].(float64) != 0 || out["totals"].(map[string]any)["matches"].(float64) != 1 {
		t.Fatalf("after undo: %d %v", code, out["totals"])
	}
	// PDF statements are refused with fin_import_format.
	mustExec(t, env.pool, `update public.fin_files set mime_type = 'application/pdf' where id = $1`, fileID)
	if code, out := env.call(env.manager, env.server.handleFinImportPreview, http.MethodPost, "/v1/finance/imports/preview", nil, body); code != 400 || out["code"] != finErrImportFormat {
		t.Fatalf("pdf: %d %v", code, out)
	}
}

func TestFinanceAdminDB(t *testing.T) {
	env := newFinTestEnv(t)
	t.Cleanup(func() {
		mustExec(t, env.pool, `delete from public.fin_categories where code = 'test_snacks'`)
		mustExec(t, env.pool, `delete from public.fin_people where name = 'Test Andrii'`)
	})
	if code, _ := env.call(env.basic, env.server.handleFinCreateCategory, http.MethodPost, "/v1/finance/categories", nil, map[string]any{"nameEn": "Test snacks"}); code != 403 {
		t.Fatalf("basic category: %d", code)
	}
	code, out := env.call(env.manager, env.server.handleFinCreateCategory, http.MethodPost, "/v1/finance/categories", nil, map[string]any{"nameEn": "Test snacks"})
	if code != 201 || out["code"] != "test_snacks" || out["namePl"] != "Test snacks" {
		t.Fatalf("category: %d %v", code, out)
	}
	cid := out["id"].(string)
	if code, out := env.call(env.manager, env.server.handleFinUpdateCategory, http.MethodPatch, "/x", map[string]string{"categoryId": cid}, map[string]any{"isActive": false}); code != 200 || out["isActive"] != false {
		t.Fatalf("deactivate: %d %v", code, out)
	}
	code, out = env.call(env.manager, env.server.handleFinCreatePerson, http.MethodPost, "/v1/finance/people", nil,
		map[string]any{"name": "Test Andrii", "kind": "employee", "monthlyRate": 5000, "taxPercent": 10, "paysAs": "salary"})
	if code != 201 || out["monthlyRate"].(float64) != 5000 {
		t.Fatalf("person: %d %v", code, out)
	}
	pid := out["id"].(string)
	if code, out := env.call(env.manager, env.server.handleFinUpdatePerson, http.MethodPatch, "/x", map[string]string{"personId": pid}, map[string]any{"taxAmount": 300}); code != 200 || out["taxPercent"] != nil {
		t.Fatalf("tax switch: %d %v", code, out)
	}
	if code, _ := env.call(env.manager, env.server.handleFinCreatePerson, http.MethodPost, "/v1/finance/people", nil, map[string]any{"name": "X", "kind": "owner_person"}); code != 400 {
		t.Fatalf("owner person without account: %d", code)
	}

	// Count cash: difference → adjustment entry; zero difference → only a marker.
	cash := env.balance("cash") + 100
	if code, out := env.create(env.manager, map[string]any{"type": "contribution", "occurredOn": time.Now().AddDate(0, 0, -1).Format("2006-01-02"),
		"amount": 100 + max(0, -cash), "fromAccountId": env.acc["owner_nick"], "toAccountId": env.acc["cash"]}); code != 201 {
		t.Fatalf("top up: %d %v", code, out)
	}
	cash = env.balance("cash")
	code, out = env.call(env.manager, env.server.handleFinCashCount, http.MethodPost, "/v1/finance/cash-count", nil, map[string]any{"countedPln": cash - 50})
	if code != 400 {
		t.Fatalf("count without reason: %d %v", code, out)
	}
	code, out = env.call(env.manager, env.server.handleFinCashCount, http.MethodPost, "/v1/finance/cash-count", nil, map[string]any{"countedPln": cash - 50, "reason": "short"})
	if code != 201 || out["differencePln"].(float64) != -50 || out["entry"] == nil || env.balance("cash") != cash-50 {
		t.Fatalf("count: %d %v", code, out)
	}
	code, out = env.call(env.manager, env.server.handleFinCashCount, http.MethodPost, "/v1/finance/cash-count", nil, map[string]any{"countedPln": cash - 50})
	if code != 201 || out["entry"] != nil {
		t.Fatalf("zero count: %d %v", code, out)
	}

	// Month close: blocked by "to verify", forced by the owner, reopened by the manager.
	month := "2021-03"
	path := map[string]string{"month": month}
	if code, out := env.create(env.owner, map[string]any{"type": "transfer", "occurredOn": "2021-03-10", "amount": 1, "fromAccountId": env.acc["bank"], "toAccountId": env.acc["cash"]}); code != 201 {
		t.Fatalf("seed entry: %d %v", code, out)
	}
	if code, out := env.call(env.manager, env.server.handleFinCloseMonth, http.MethodPost, "/x", path, nil); code != 409 || out["code"] != finErrValidation {
		t.Fatalf("close blocked: %d %v", code, out)
	}
	if code, out := env.call(env.manager, env.server.handleFinCloseMonth, http.MethodPost, "/x", path, map[string]any{"force": true}); code != 409 {
		t.Fatalf("manager force: %d %v", code, out)
	}
	if code, out := env.call(env.owner, env.server.handleFinCloseMonth, http.MethodPost, "/x", path, map[string]any{"force": true}); code != 200 || out["isClosed"] != true {
		t.Fatalf("owner force: %d %v", code, out)
	}
	if code, out := env.call(env.manager, env.server.handleFinReopenMonth, http.MethodPost, "/x", path, nil); code != 200 || out["isClosed"] != false {
		t.Fatalf("reopen: %d %v", code, out)
	}
	mustExec(t, env.pool, `delete from public.fin_month_closes where office_id = $1 and month = '2021-03-01'`, env.office)

	// Settings: manager changes the EUR rate, basic cannot.
	if code, _ := env.call(env.basic, env.server.handleFinPutSettings, http.MethodPut, "/x", nil, map[string]any{"eurRate": 4.5}); code != 403 {
		t.Fatalf("basic settings: %d", code)
	}
	if code, out := env.call(env.manager, env.server.handleFinPutSettings, http.MethodPut, "/x", nil, map[string]any{"eurRate": 4.44}); code != 200 {
		t.Fatalf("settings: %d %v", code, out)
	}
}

func TestFinanceCrmLinkDB(t *testing.T) {
	env := newFinTestEnv(t)
	ctx := context.Background()
	leadID := uuid.New()
	mustExec(t, env.pool, `insert into public.leads (id, office_id, external_lead_id, name, phone) values ($1, $2, $3, 'Test Żaneta Kowalskaxq', '+48600000000')`, leadID, env.office, leadID.String())
	t.Cleanup(func() { mustExec(t, env.pool, `delete from public.leads where id = $1`, leadID) })
	var ref string
	if err := env.pool.QueryRow(ctx, `select reference_id from public.leads where id = $1`, leadID).Scan(&ref); err != nil {
		t.Fatal(err)
	}
	if code, _ := env.call(env.basic, env.server.handleFinCrmLeads, http.MethodGet, "/v1/finance/crm-leads?q="+ref, nil, nil); code != 403 {
		t.Fatalf("basic searches leads: %d", code)
	}
	if code, _ := env.call(env.manager, env.server.handleFinCrmLeads, http.MethodGet, "/v1/finance/crm-leads?q=w9", nil, nil); code != 400 {
		t.Fatalf("short query: %d", code)
	}
	code, out := env.call(env.manager, env.server.handleFinCrmLeads, http.MethodGet, "/v1/finance/crm-leads?q=kowalskax", nil, nil)
	items, _ := out["items"].([]any)
	if code != 200 || len(items) != 1 || items[0].(map[string]any)["code"] != ref {
		t.Fatalf("search by name: %d %v", code, out)
	}
	code, out = env.call(env.manager, env.server.handleFinCreateProject, http.MethodPost, "/v1/finance/projects", nil,
		map[string]any{"name": "Test link", "contractValue": 0, "crmCode": ref})
	if code != 201 {
		t.Fatalf("create: %d %v", code, out)
	}
	pid := out["project"].(map[string]any)["id"].(string)
	day := time.Now().AddDate(0, 0, -1).Format("2006-01-02")
	if code, out := env.create(env.manager, map[string]any{"type": "expense", "occurredOn": day, "amount": 500, "fromAccountId": env.acc["bank"],
		"categoryId": env.cat["transport"], "comment": "Transport KOWALSKAXQ kuchnia"}); code != 201 {
		t.Fatalf("income: %d %v", code, out)
	}
	code, out = env.call(env.manager, env.server.handleFinProjectSuggestions, http.MethodGet, "/v1/finance/projects/"+pid+"/suggestions",
		map[string]string{"projectId": pid}, nil)
	items, _ = out["items"].([]any)
	if code != 200 || len(items) != 1 {
		t.Fatalf("suggestions: %d %v", code, out)
	}

	// Skip hides it for this project; ?skipped=1 lists it; restore offers it again.
	eid := items[0].(map[string]any)["id"].(string)
	path := map[string]string{"projectId": pid}
	skipURL := "/v1/finance/projects/" + pid + "/suggestions/skips"
	if code, _ := env.call(env.basic, env.server.handleFinProjectSuggestionSkips, http.MethodPut, skipURL, path,
		map[string]any{"entryIds": []string{eid}, "skipped": true}); code != 403 {
		t.Fatalf("basic skip: %d", code)
	}
	if code, out := env.call(env.manager, env.server.handleFinProjectSuggestionSkips, http.MethodPut, skipURL, path,
		map[string]any{"entryIds": []string{eid}, "skipped": true}); code != 200 || out["changed"] != float64(1) {
		t.Fatalf("skip: %d %v", code, out)
	}
	code, out = env.call(env.manager, env.server.handleFinProjectSuggestions, http.MethodGet, "/v1/finance/projects/"+pid+"/suggestions", path, nil)
	items, _ = out["items"].([]any)
	if code != 200 || len(items) != 0 || out["skippedCount"] != float64(1) {
		t.Fatalf("after skip: %d %v", code, out)
	}
	code, out = env.call(env.manager, env.server.handleFinProjectSuggestions, http.MethodGet, "/v1/finance/projects/"+pid+"/suggestions?skipped=1", path, nil)
	items, _ = out["items"].([]any)
	if code != 200 || len(items) != 1 {
		t.Fatalf("skipped list: %d %v", code, out)
	}
	if code, out := env.call(env.manager, env.server.handleFinProjectSuggestionSkips, http.MethodPut, skipURL, path,
		map[string]any{"entryIds": []string{eid}, "skipped": false}); code != 200 || out["changed"] != float64(1) {
		t.Fatalf("restore: %d %v", code, out)
	}
	code, out = env.call(env.manager, env.server.handleFinProjectSuggestions, http.MethodGet, "/v1/finance/projects/"+pid+"/suggestions", path, nil)
	items, _ = out["items"].([]any)
	if code != 200 || len(items) != 1 || out["skippedCount"] != float64(0) {
		t.Fatalf("after restore: %d %v", code, out)
	}
}
