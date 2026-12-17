-- Finance portal (F1): entries (one row = one movement FROM → TO), audit trail, files, bank imports.
-- Brief FB0 §1/§3.
--
-- * Amounts are positive numeric(14,2); direction comes from the accounts. amount_pln = round(amount*rate, 2)
--   is stored (PLN rows: rate 1). Balances and reports are computed (20261217120200_fin_functions.sql).
-- * Shapes per type (structural checks here; business rules such as "contribution comes from an owner
--   account" and "Paid by is required for Owner Banaszek" live in the API):
--     expense      from = account, to = null, category required unless status = needs_category
--     contribution from = account, to = account
--     income       from = null,    to = account (project required by the API for manual entries)
--     transfer     from = account, to = account, from <> to
--     adjustment   from = the adjusted account, to = null, adj_sign ±1, comment required
-- * Soft delete (deleted_at) — excluded from balances, kept for history.
-- * fin_bank_lines.fingerprint is unique among lines that were not undone (undo frees it for re-import).
-- * Bucket finance-files: private, 1 MB, jpeg/png/webp/pdf/csv (F-D8).
--
-- v1 impact: none (new tables only).

begin;

create table if not exists public.fin_files (
  id uuid primary key default gen_random_uuid(),
  office_id uuid not null references public.offices (id) on delete cascade,
  entry_id uuid,
  import_id uuid,
  purpose text not null default 'receipt' check (purpose in ('receipt', 'import')),
  file_name text not null check (char_length(btrim(file_name)) between 1 and 255),
  storage_bucket text not null default 'finance-files',
  storage_path text not null,
  mime_type text not null check (mime_type in ('image/jpeg', 'image/png', 'image/webp', 'application/pdf', 'text/csv')),
  size_bytes bigint not null check (size_bytes > 0 and size_bytes <= 1048576),
  status text not null default 'awaiting_upload' check (status in ('awaiting_upload', 'ready', 'blocked')),
  uploaded_by uuid references public.profiles (id),
  created_at timestamptz not null default now(),
  deleted_at timestamptz,
  deleted_by uuid references public.profiles (id)
);

create table if not exists public.fin_bank_imports (
  id uuid primary key default gen_random_uuid(),
  office_id uuid not null references public.offices (id) on delete cascade,
  account_id uuid not null references public.fin_accounts (id),
  file_id uuid references public.fin_files (id),
  format text not null default 'erste_csv',
  period_from date,
  period_to date,
  statement_balance numeric(14,2),
  statement_date date,
  lines_total int not null default 0,
  lines_imported int not null default 0,
  lines_matched int not null default 0,
  lines_duplicate int not null default 0,
  imported_by uuid references public.profiles (id),
  imported_at timestamptz not null default now(),
  undone_by uuid references public.profiles (id),
  undone_at timestamptz
);
create index if not exists fin_bank_imports_office_idx on public.fin_bank_imports (office_id, imported_at desc);

create table if not exists public.fin_bank_lines (
  id uuid primary key default gen_random_uuid(),
  office_id uuid not null references public.offices (id) on delete cascade,
  import_id uuid not null references public.fin_bank_imports (id) on delete cascade,
  account_id uuid not null references public.fin_accounts (id),
  line_no int not null,
  booked_on date not null,
  amount numeric(14,2) not null check (amount <> 0),
  currency text not null default 'PLN',
  counterparty text,
  description text,
  balance_after numeric(14,2),
  fingerprint text not null,
  entry_id uuid,
  matched boolean not null default false,
  undone_at timestamptz
);
create unique index if not exists fin_bank_lines_fingerprint_uq on public.fin_bank_lines (fingerprint) where undone_at is null;
create index if not exists fin_bank_lines_import_idx on public.fin_bank_lines (import_id, line_no);

create table if not exists public.fin_entries (
  id uuid primary key default gen_random_uuid(),
  office_id uuid not null references public.offices (id) on delete cascade,
  type text not null check (type in ('expense', 'contribution', 'income', 'transfer', 'adjustment')),
  occurred_on date not null,
  amount numeric(14,2) not null check (amount > 0),
  currency text not null default 'PLN' check (currency in ('PLN', 'EUR')),
  rate numeric(10,4) not null default 1 check (rate > 0),
  amount_pln numeric(14,2) not null check (amount_pln > 0),
  from_account_id uuid references public.fin_accounts (id),
  to_account_id uuid references public.fin_accounts (id),
  adj_sign smallint check (adj_sign is null or adj_sign in (-1, 1)),
  category_id uuid references public.fin_categories (id),
  person_id uuid references public.fin_people (id),
  project_id uuid references public.fin_projects (id),
  project_line_id uuid references public.fin_project_lines (id) on delete set null,
  for_period date check (for_period is null or extract(day from for_period) = 1),
  comment text check (comment is null or char_length(comment) <= 1000),
  status text not null default 'to_verify' check (status in ('to_verify', 'verified', 'needs_category')),
  source text not null default 'manual' check (source in ('manual', 'ledger', 'bank')),
  source_ref text check (source_ref is null or char_length(source_ref) <= 200),
  bank_line_id uuid references public.fin_bank_lines (id) on delete set null,
  created_by uuid references public.profiles (id),
  created_at timestamptz not null default now(),
  updated_by uuid references public.profiles (id),
  updated_at timestamptz not null default now(),
  version int not null default 1,
  deleted_at timestamptz,
  deleted_by uuid references public.profiles (id),
  constraint fin_entries_pln_rate check (currency <> 'PLN' or rate = 1),
  constraint fin_entries_expense_shape check (type <> 'expense' or (
    from_account_id is not null and to_account_id is null
    and (category_id is not null or status = 'needs_category'))),
  constraint fin_entries_contribution_shape check (type <> 'contribution' or (
    from_account_id is not null and to_account_id is not null and from_account_id <> to_account_id)),
  constraint fin_entries_income_shape check (type <> 'income' or (from_account_id is null and to_account_id is not null)),
  constraint fin_entries_transfer_shape check (type <> 'transfer' or (
    from_account_id is not null and to_account_id is not null and from_account_id <> to_account_id)),
  constraint fin_entries_adjustment_shape check ((type = 'adjustment') = (adj_sign is not null)
    and (type <> 'adjustment' or (from_account_id is not null and to_account_id is null
      and char_length(btrim(coalesce(comment, ''))) > 0))),
  constraint fin_entries_line_needs_project check (project_line_id is null or project_id is not null)
);
create index if not exists fin_entries_office_date_idx on public.fin_entries (office_id, occurred_on desc, created_at desc);
create index if not exists fin_entries_project_idx on public.fin_entries (project_id) where project_id is not null;
create index if not exists fin_entries_person_idx on public.fin_entries (person_id) where person_id is not null;
create index if not exists fin_entries_category_idx on public.fin_entries (category_id) where category_id is not null;
create index if not exists fin_entries_status_idx on public.fin_entries (office_id, status) where deleted_at is null;
create index if not exists fin_entries_from_idx on public.fin_entries (from_account_id, occurred_on);
create index if not exists fin_entries_to_idx on public.fin_entries (to_account_id, occurred_on);

create table if not exists public.fin_entry_history (
  id uuid primary key default gen_random_uuid(),
  entry_id uuid not null references public.fin_entries (id) on delete cascade,
  action text not null check (action in ('create', 'update', 'delete', 'verify', 'attach', 'detach')),
  changed_by uuid references public.profiles (id),
  changed_at timestamptz not null default now(),
  before jsonb,
  after jsonb
);
create index if not exists fin_entry_history_entry_idx on public.fin_entry_history (entry_id, changed_at);

alter table public.fin_files drop constraint if exists fin_files_entry_fk;
alter table public.fin_files add constraint fin_files_entry_fk foreign key (entry_id) references public.fin_entries (id) on delete set null;
alter table public.fin_files drop constraint if exists fin_files_import_fk;
alter table public.fin_files add constraint fin_files_import_fk foreign key (import_id) references public.fin_bank_imports (id) on delete set null;
create index if not exists fin_files_entry_idx on public.fin_files (entry_id) where entry_id is not null;
alter table public.fin_bank_lines drop constraint if exists fin_bank_lines_entry_fk;
alter table public.fin_bank_lines add constraint fin_bank_lines_entry_fk foreign key (entry_id) references public.fin_entries (id) on delete set null;
alter table public.fin_cash_counts drop constraint if exists fin_cash_counts_entry_fk;
alter table public.fin_cash_counts add constraint fin_cash_counts_entry_fk foreign key (entry_id) references public.fin_entries (id) on delete set null;

-- Storage bucket (private, 1 MB, F-D8) ---------------------------------------------------------
insert into storage.buckets (id, name, public, file_size_limit, allowed_mime_types)
values ('finance-files', 'finance-files', false, 1048576,
  array['image/jpeg', 'image/png', 'image/webp', 'application/pdf', 'text/csv'])
on conflict (id) do update set
  public = false,
  file_size_limit = excluded.file_size_limit,
  allowed_mime_types = excluded.allowed_mime_types;

-- RLS and grants -------------------------------------------------------------------------------
do $$
declare t text;
begin
  foreach t in array array['fin_files', 'fin_bank_imports', 'fin_bank_lines', 'fin_entries', 'fin_entry_history']
  loop
    execute format('alter table public.%I enable row level security', t);
    execute format('drop policy if exists %I on public.%I', t || '_api_runtime', t);
    execute format('create policy %I on public.%I for all to kolss_api using (true) with check (true)', t || '_api_runtime', t);
  end loop;
end $$;

grant select, insert, update on public.fin_files to kolss_api;
grant select, insert, update on public.fin_bank_imports to kolss_api;
grant select, insert, update on public.fin_bank_lines to kolss_api;
grant select, insert, update on public.fin_entries to kolss_api;
grant select, insert on public.fin_entry_history to kolss_api;

commit;
