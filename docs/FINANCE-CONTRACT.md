# Finance portal contract (API 2.51.0)

Plan and decisions F-D1…F-D12: `kolss/web/.agents/skills/how-to-dev-kolss/references/finance-portal-plan.md`;
development brief FB0: `finance-portal-dev-prompt.md` in the same folder.
Exact shapes: `api/openapi.yaml`, tag `Finance`. This file records the rules the shapes do not show.

## Deviations from FB0

Additions only; no endpoint, field or error code of FB0 §4 was renamed.

1. **Extra columns / table.** `fin_accounts.code` (`bank`, `cash`, `credit`, `owner_nick`, `owner_banaszek`, `legacy`)
   so the API finds the owner accounts without display names. `fin_people` has the board fields `job_title`,
   `monthly_rate`, `tax_amount` / `tax_percent`, `pays_as`. New table `fin_cash_counts` (Count cash marker, also
   when the difference is 0). `fin_bank_lines.undone_at`: the fingerprint is unique among lines not undone, so an undone
   statement can be imported again.
2. **Extra error codes.** `fin_not_found` (404), `fin_file_already_confirmed`, `fin_file_not_uploaded`,
   `fin_import_conflict` (409, two imports of the same lines at once), `fin_import_not_latest` (409, undo of an older import).
   Generic `idempotency_key_required` / `idempotency_conflict` as in the rest of the API.
3. **Paths with ids.** FB0 lists `PATCH /v1/finance/categories` and `/people`; they are
   `PATCH /v1/finance/categories/{categoryId}` and `PATCH /v1/finance/people/{personId}`.
4. **Extra fields.** `POST /v1/finance/entries` accepts `fileIds` (receipts uploaded before the entry exists, mobile flow).
   Entry create / patch / delete answer `{entry, balances}` (balances = Bank / Cash / Credit, for the mobile toast).
   `GET /v1/finance/entries/{id}` `permissions` also has `canAttach`. Overview and lookups carry `today`.
5. **Month close readiness.** Closing needs 0 to verify, 0 needs category, no bank mismatch, else **409 `fin_validation`**
   with `fieldErrors` `toVerify` / `needsCategory` / `mismatch`. Only the owner may send `{force: true}`.
   Reopen: manager + owner (FB0 §1; the board says "admin only").
6. **`financeRole` for super admins** in `GET /v1/users` is `owner`; `PUT …/finance-access` refuses super admins.
7. **XLSX** is not offered: `format=csv` only (FB0 §2, no new dependency). The CRM keeps the XLSX button disabled.

## Data

| Table | Purpose |
|---|---|
| `fin_members` | Finance access: `basic` or `manager` (super admin is implicit `owner`, never stored) |
| `fin_access_log` | grant / change_role / revoke, who and when |
| `fin_settings` | Per office: default EUR rate (4.4400) |
| `fin_accounts` | Money places. Seed (Warsaw/Legionowo): Erste PLN, Cash box, Credit, Owner Nick, Owner Banaszek, Unspecified (Ledger) (inactive, legacy) |
| `fin_people` | Recipients / payers / owner people. Seed: Paulina, Norbert → Owner Banaszek; Nick → Owner Nick |
| `fin_categories` | 24 expense + 2 income categories (codes in FB0 §3), names uk/pl/en |
| `fin_projects`, `fin_project_lines` | Finance projects and hand-made budget lines; optional `crm_project_id` / `crm_code` link only |
| `fin_entries` | One row = one movement FROM → TO (soft delete, `version`) |
| `fin_entry_history` | create / update / delete / verify / attach / detach with before/after jsonb |
| `fin_files` | Receipts and statements (bucket `finance-files`, 1 MB) |
| `fin_bank_imports`, `fin_bank_lines` | Statement imports and raw lines (fingerprint) |
| `fin_month_closes` | Closed while `closed_at` set and `reopened_at` null |
| `fin_cash_counts` | Count cash results |

SQL helpers (migration `20261217120200_fin_functions.sql`): view `fin_entry_effects`, functions `fin_balances`,
`fin_owner_contributions`, `fin_spending`, `fin_salaries`, `fin_project_totals`, `fin_project_line_totals`, `fin_cashflow`.
Balances are never stored.

## Access

- Role: super admin → `owner`; `fin_members` row → `basic` | `manager`; else every `/v1/finance/*` answers 403 `fin_forbidden`.
  `/v1/me` → `permissions.canViewFinance`, `canManageFinance`, `financeRole`.
- Access is granted only by the super admin: `PUT /v1/users/{userId}/finance-access {role}`, `DELETE …`.
  Locally: sign in as `admin@kolss.local` (super admin = owner) or grant a seed user, e.g.
  `insert into public.fin_members (profile_id, role) select id, 'basic' from auth.users where email = 'warsaw@kolss.local';`
- Rights matrix:

| Action | basic | manager | owner |
|---|---|---|---|
| View everything, add entries (not adjustments), attach receipts | ✓ | ✓ | ✓ |
| Edit / delete an entry | own, `to_verify`, month open | any, month open | always |
| Verify, bulk, set status | – | month open | always |
| Bank import, projects, categories, people, count cash, settings, close / reopen month | – | ✓ | ✓ |
| Force-close a month that is not ready | – | – | ✓ |

- Closed month: any write dated in it (create, patch of the old or new date, delete, bulk, attach, import line, undo) → 409
  `fin_month_closed`, except the owner.

## Entries

Amounts are positive, at most 2 decimals; direction comes from the accounts.

| type | from | to | other rules |
|---|---|---|---|
| expense | bank / cash / credit / owner | – | category (expense) required unless `needs_category`; `forPeriod` (YYYY-MM) required for Salary / Contractor |
| contribution | owner account | bank / cash | no category |
| income | – (client) | bank / cash | `projectId` required for manual entries; category optional (income kind) |
| transfer | bank / cash | bank / cash, ≠ from | no category |
| adjustment | the adjusted account | – | `adjSign` ±1, `comment` = reason; manager+ (normally created by Count cash) |

- Any money from **Owner Banaszek** needs `personId` = a person linked to that owner account (Paulina / Norbert).
- Money from an owner account counts as that owner's contribution in reports (expense + contribution in one entry).
- EUR: `rate` defaults to `fin_settings.eur_rate`, editable per entry; `amountPln = round(amount × rate, 2)`. PLN rate is 1.
- New entries: `status=to_verify`, `source=manual`. Imported lines: `source=bank`, `status=needs_category` until a
  category (expense) or project (income) is set — PATCH or bulk then moves them to `to_verify`.
- Inactive accounts / categories / people cannot be chosen for new references (an existing one may stay on edit);
  the legacy account is never selectable for manual entries.
- PATCH is partial: keys present replace the stored values (null clears); `version` is required.
- `direction`: in (income, contribution, +adjustment), out (expense, −adjustment), move (transfer).
  `signedPln` follows it (transfer positive). List `totals` exclude transfers.
- Soft-deleted entries are excluded from balances, reports and lists; `status=deleted` lists them.

## Balances and Overview

- Account balance = Σ to-amounts − Σ from-amounts (adjustment: `adjSign × amount`). Owner accounts and Credit go negative.
- `totalAvailablePln` = bank + cash + credit (credit negative = bank + cash − credit used).
- Bank tile: newest not-undone import gives `statementBalance` / `statementDate`; `mismatchPln` = computed balance on
  that date − statement balance (absent when 0). Cash tile: `lastEntryAt`, `countedAt`.
- The legacy account tile is returned only when its balance ≠ 0.
- `lastUpdated` = newest of entry created/updated and import time, with the name.
- `month`: current office month; in = income + contributions, out = expenses (owner-pocket included), transfers and
  adjustments excluded; top 5 expense categories.
- `owners.period` defaults to the current month (`from` / `to` override); `allTime`; `leader` by all-time PLN.

## Files

- Two steps like lead documents: `POST /v1/finance/files` → PUT the bytes to `uploadUrl` with `headers` →
  `POST /v1/finance/files/{id}/confirm`. The API HEADs the object; > 1 MB marks it `blocked` and answers `fin_file_too_large`.
- Allowed: jpeg, png, webp, pdf, csv (`.csv` is always stored as text/csv). HEIC must be converted by the client.
- Receipts: any finance role, on a non-deleted entry in an open month (owner always); or without `entryId` and then
  linked by `fileIds` on create (the uploader's own files; managers any).
- Delete: uploader or manager+; soft delete (object stays in the private bucket).
- Downloads only through `GET /v1/finance/files/{id}/download-url` (5 minutes).

## Bank import (Erste Bank Polska)

1. Upload the CSV with `purpose=import` (manager+), confirm.
2. `POST /v1/finance/imports/preview {fileId, accountId}` → lines with `duplicate`, `matchEntryId`, `monthClosed`, statement
   balance (balance after the newest line), period.
3. `POST /v1/finance/imports {fileId, accountId, lineIds?}` → duplicates skipped, matches linked (`bank_line_id`), the rest
   become `needs_category` entries (negative → expense from the account, positive → income to it), `sourceRef`
   `Erste YYYY-MM-DD line N`, comment = counterparty — description.
4. `POST /v1/finance/imports/{id}/undo` → only the newest not-undone import.

Parser (`internal/crmapi/fin_erste.go`, pure, tested): columns `Data operacji` / `Data transakcji` / `Data księgowania`,
`Operacja` (counterparty = first line, description = rest) or `Nadawca / Odbiorca` + `Tytuł`, `Kwota` (signed,
`-13 745,00 PLN`), `Saldo` / `Saldo po operacji`, optional `Waluta`; `;`, `,` or tab; UTF-8 (BOM ok) or CP1250; dates
`08 gru 2026`, `08.12.2026`, ISO; header may follow a preamble; rows without a date or amount are skipped. PDF →
`fin_import_format` "PDF is not parsed, upload the CSV export". When the owner brings the real file, extend
`ersteFindColumns` and add the sample to `fin_erste_test.go`.

- Fingerprint = sha256(account, date, amount, counterparty, description, balance after, occurrence of identical lines).
- Match = non-deleted, non-bank entry without a bank line on the same account (out: from, in: to), same date, same PLN amount.

## Projects

`expectedMarginPln = contractValuePln − Σ planned`, `marginPct = expectedMargin / contract`, `currentMarginPln = received − spent`,
line `actualPln` = Σ expenses linked to the line, `unassignedSpentPln` = project expenses without a line. EUR contracts use the
office EUR rate. `overBudget` = a line or the whole project spent more than planned. Deleting a line keeps the entries' project.

## Reports

`GET /v1/finance/reports/{kind}?from&to[&format=csv]`; default 1 Jan of the current year → today.

- `owners`: `nick` / `banaszek` `{pln, eur}`, `byPerson[]`, `byKind` (`nick_contribution`, `banaszek_expense`, …), `months[]`,
  `difference {pln, eur}`, `leader`, `eurRate`. EUR: EUR entries keep the € amount; PLN entries ÷ office rate.
- `spending`: `months[]`, `categories[] {categoryId, code, names, totalPln, months{YYYY-MM: pln}}` (categoryId null = needs
  category), `bySource[]`, `totalPln`.
- `salaries`: `periods[]` newest first `{period, paidPln, people[] {personId, name, kind, paysAs, monthlyRatePln, taxPln, paidPln,
  leftPln, status}}`; status `not_paid | partly_paid | paid | rate_not_set`. A period lists people paid in it plus active
  employees / contractors with a monthly rate (up to the current month). Period = `forPeriod`, else the entry month.
- `projects`: `items[]` (FinProject), `totals`, `allTime` (true when no from/to).
- `cashflow`: `accounts[] {accountId, code, kind, name, months[] {month, openingPln, inPln, outPln, closingPln}}` for bank,
  cash, credit (legacy only when it moved).
- CSV: UTF-8 BOM, comma, dot decimals; columns in the `header` of each report function in `fin_reports.go`.

## Count cash

`POST /v1/finance/cash-count {countedPln, reason?}` (manager+). Difference 0 → marker only. Otherwise `reason` is required
and an `adjustment` (to verify, dated today) brings the cash balance to the counted amount.

## Idempotency

`Idempotency-Key` is required on every POST and honoured when sent on PATCH / PUT / DELETE (replays return the stored response).

## 2.50.0 (2026-12-19)

Project budget lines get `currency` (PLN/EUR), `rate` (1 for PLN; EUR default = office EUR rate, editable), `comment` and computed `plannedPln` = planned × rate. Project totals (`plannedPln`, expected margin, over-budget) use `plannedPln`. Migration `20261219100000_fin_project_lines_currency.sql`.

## 2.51.0 (2026-12-19)

`GET /v1/finance/crm-leads?q=` (manager+): read-only search of the office's leads by code prefix or client name (min 3 chars), with the lead's CRM project id, latest signed contract (amount, currency) and the Finance project already using the code. `GET /v1/finance/projects/{id}/suggestions` (manager+): unlinked income/expense entries whose comment or bank counterparty contains the project name, CRM code or client name (Polish diacritics folded). Linking uses the existing bulk `set_project`. `PUT /v1/finance/projects/{id}/suggestions/skips` `{entryIds, skipped}` (manager+, 2.52.0) hides entries from that project's suggestions for every user (`fin_project_suggestion_skips`) or restores them; the suggestions answer carries `skippedCount`, and `?skipped=1` lists the skipped ones.
