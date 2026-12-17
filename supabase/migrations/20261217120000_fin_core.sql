-- Finance portal (F1): access, settings, accounts, people, categories, projects, month closes.
-- Plan: .agents/skills/how-to-dev-kolss/references/finance-portal-plan.md (F-D1…F-D12), brief FB0 §3.
--
-- * Access (F-D2, F-D12): super_admin is implicit (role "owner" in the API); everybody else needs a
--   fin_members row (basic | manager). Removing access deletes the row; fin_access_log keeps the trail.
-- * Warsaw only (F-D1): every office-scoped table has office_id; the seed targets the office with
--   code 'warsaw' (Legionowo salon).
-- * Accounts carry a stable `code` (bank, cash, credit, owner_nick, owner_banaszek, legacy) so the
--   API can find "Owner Nick" / "Owner Banaszek" without relying on display names.
-- * `Unspecified (Ledger)` (kind legacy, inactive) only holds imported Ledger rows without an account.
-- * fin_people has the "Categories & people" board fields (job title, monthly rate, tax, pays as).
-- * fin_cash_counts records "Count cash" markers (also when the difference is 0).
--
-- Authorization lives in the API (Go). RLS is enabled as legacy defence; the API role gets an explicit
-- runtime policy like HR. v1 impact: none (new tables only).

begin;

create table if not exists public.fin_members (
  profile_id uuid primary key references public.profiles (id) on delete cascade,
  role text not null check (role in ('basic', 'manager')),
  granted_by uuid references public.profiles (id),
  granted_at timestamptz not null default now(),
  updated_at timestamptz not null default now()
);

create table if not exists public.fin_access_log (
  id uuid primary key default gen_random_uuid(),
  profile_id uuid not null references public.profiles (id) on delete cascade,
  action text not null check (action in ('grant', 'change_role', 'revoke')),
  role text check (role is null or role in ('basic', 'manager')),
  changed_by uuid references public.profiles (id),
  changed_at timestamptz not null default now()
);
create index if not exists fin_access_log_profile_idx on public.fin_access_log (profile_id, changed_at desc);

create table if not exists public.fin_settings (
  office_id uuid primary key references public.offices (id) on delete cascade,
  eur_rate numeric(10,4) not null default 4.4400 check (eur_rate > 0),
  updated_at timestamptz not null default now(),
  updated_by uuid references public.profiles (id)
);

create table if not exists public.fin_accounts (
  id uuid primary key default gen_random_uuid(),
  office_id uuid not null references public.offices (id) on delete cascade,
  code text check (code is null or code ~ '^[a-z0-9_]{1,40}$'),
  kind text not null check (kind in ('bank', 'cash', 'credit', 'owner', 'legacy')),
  name text not null check (char_length(btrim(name)) between 1 and 80),
  currency text not null default 'PLN' check (currency in ('PLN', 'EUR')),
  is_active boolean not null default true,
  sort smallint not null default 0,
  created_at timestamptz not null default now(),
  unique (office_id, code)
);
create index if not exists fin_accounts_office_idx on public.fin_accounts (office_id, sort);

create table if not exists public.fin_people (
  id uuid primary key default gen_random_uuid(),
  office_id uuid not null references public.offices (id) on delete cascade,
  kind text not null check (kind in ('employee', 'contractor', 'owner_person', 'client', 'company')),
  name text not null check (char_length(btrim(name)) between 1 and 120),
  job_title text check (job_title is null or char_length(job_title) <= 120),
  profile_id uuid references public.profiles (id) on delete set null,
  owner_account_id uuid references public.fin_accounts (id),
  monthly_rate numeric(14,2) check (monthly_rate is null or monthly_rate >= 0),
  tax_amount numeric(14,2) check (tax_amount is null or tax_amount >= 0),
  tax_percent numeric(5,2) check (tax_percent is null or (tax_percent >= 0 and tax_percent <= 100)),
  pays_as text check (pays_as is null or pays_as in ('salary', 'contractor')),
  is_active boolean not null default true,
  created_at timestamptz not null default now(),
  updated_at timestamptz not null default now(),
  constraint fin_people_tax_one check (tax_amount is null or tax_percent is null),
  constraint fin_people_owner_account check ((kind = 'owner_person') = (owner_account_id is not null))
);
create index if not exists fin_people_office_idx on public.fin_people (office_id, name);

create table if not exists public.fin_categories (
  id uuid primary key default gen_random_uuid(),
  office_id uuid not null references public.offices (id) on delete cascade,
  code text not null check (code ~ '^[a-z0-9_]{1,40}$'),
  name_uk text not null check (char_length(btrim(name_uk)) between 1 and 80),
  name_pl text not null check (char_length(btrim(name_pl)) between 1 and 80),
  name_en text not null check (char_length(btrim(name_en)) between 1 and 80),
  icon text check (icon is null or char_length(icon) <= 40),
  kind text not null default 'expense' check (kind in ('expense', 'income')),
  sort smallint not null default 0,
  is_active boolean not null default true,
  created_at timestamptz not null default now(),
  updated_at timestamptz not null default now(),
  unique (office_id, code)
);

create table if not exists public.fin_projects (
  id uuid primary key default gen_random_uuid(),
  office_id uuid not null references public.offices (id) on delete cascade,
  name text not null check (char_length(btrim(name)) between 1 and 160),
  crm_project_id uuid references public.projects (id) on delete set null,
  crm_code text check (crm_code is null or char_length(crm_code) <= 20),
  contract_value numeric(14,2) not null default 0 check (contract_value >= 0),
  currency text not null default 'PLN' check (currency in ('PLN', 'EUR')),
  status text not null default 'active' check (status in ('active', 'done', 'archived')),
  started_on date,
  note text check (note is null or char_length(note) <= 2000),
  created_by uuid references public.profiles (id),
  created_at timestamptz not null default now(),
  updated_at timestamptz not null default now()
);
create index if not exists fin_projects_office_idx on public.fin_projects (office_id, status);

create table if not exists public.fin_project_lines (
  id uuid primary key default gen_random_uuid(),
  project_id uuid not null references public.fin_projects (id) on delete cascade,
  name text not null check (char_length(btrim(name)) between 1 and 120),
  category_id uuid references public.fin_categories (id) on delete set null,
  planned numeric(14,2) not null default 0 check (planned >= 0),
  sort smallint not null default 0,
  created_at timestamptz not null default now()
);
create index if not exists fin_project_lines_project_idx on public.fin_project_lines (project_id, sort);

-- A month is closed while closed_at is set and reopened_at is null. Reopen keeps who/when.
create table if not exists public.fin_month_closes (
  office_id uuid not null references public.offices (id) on delete cascade,
  month date not null check (extract(day from month) = 1),
  closed_by uuid references public.profiles (id),
  closed_at timestamptz,
  reopened_by uuid references public.profiles (id),
  reopened_at timestamptz,
  primary key (office_id, month)
);

create table if not exists public.fin_cash_counts (
  id uuid primary key default gen_random_uuid(),
  office_id uuid not null references public.offices (id) on delete cascade,
  account_id uuid not null references public.fin_accounts (id),
  computed_pln numeric(14,2) not null,
  counted_pln numeric(14,2) not null,
  reason text check (reason is null or char_length(reason) <= 1000),
  entry_id uuid,
  counted_by uuid references public.profiles (id),
  counted_at timestamptz not null default now()
);
create index if not exists fin_cash_counts_account_idx on public.fin_cash_counts (account_id, counted_at desc);

-- Seed: Warsaw (Legionowo) office -------------------------------------------------------------
insert into public.fin_settings (office_id, eur_rate)
select id, 4.4400 from public.offices where code = 'warsaw'
on conflict (office_id) do nothing;

insert into public.fin_accounts (office_id, code, kind, name, is_active, sort)
select o.id, a.code, a.kind, a.name, a.is_active, a.sort
from public.offices o
cross join (values
  ('bank', 'bank', 'Erste PLN', true, 1),
  ('cash', 'cash', 'Cash box', true, 2),
  ('credit', 'credit', 'Credit', true, 3),
  ('owner_nick', 'owner', 'Owner Nick', true, 4),
  ('owner_banaszek', 'owner', 'Owner Banaszek', true, 5),
  ('legacy', 'legacy', 'Unspecified (Ledger)', false, 9)
) as a (code, kind, name, is_active, sort)
where o.code = 'warsaw'
on conflict (office_id, code) do nothing;

insert into public.fin_people (office_id, kind, name, owner_account_id)
select o.id, 'owner_person', p.name, acc.id
from public.offices o
cross join (values ('Paulina', 'owner_banaszek'), ('Norbert', 'owner_banaszek'), ('Nick', 'owner_nick')) as p (name, account_code)
join public.fin_accounts acc on acc.office_id = o.id and acc.code = p.account_code
where o.code = 'warsaw'
  and not exists (select 1 from public.fin_people x where x.office_id = o.id and x.kind = 'owner_person' and x.name = p.name);

insert into public.fin_categories (office_id, code, name_en, name_uk, name_pl, icon, kind, sort)
select o.id, c.code, c.name_en, c.name_uk, c.name_pl, c.icon, c.kind, c.sort
from public.offices o
cross join (values
  ('salary', 'Salary', 'Зарплата', 'Wynagrodzenie', 'wallet', 'expense', 1),
  ('contractor', 'Contractor', 'Підрядник', 'Podwykonawca', 'handshake', 'expense', 2),
  ('fuel', 'Fuel', 'Пальне', 'Paliwo', 'fuel', 'expense', 3),
  ('transport', 'Transport', 'Транспорт', 'Transport', 'truck', 'expense', 4),
  ('rent', 'Rent', 'Оренда', 'Czynsz', 'home', 'expense', 5),
  ('office', 'Office', 'Офіс', 'Biuro', 'building', 'expense', 6),
  ('utilities', 'Utilities', 'Комунальні', 'Media', 'bolt', 'expense', 7),
  ('phones', 'Phones', 'Телефони', 'Telefony', 'phone', 'expense', 8),
  ('software', 'Software', 'Програми', 'Oprogramowanie', 'laptop', 'expense', 9),
  ('advertising', 'Advertising', 'Реклама', 'Reklama', 'megaphone', 'expense', 10),
  ('exhibition', 'Exhibition', 'Виставка', 'Targi', 'stand', 'expense', 11),
  ('production', 'Production (factory)', 'Виробництво (фабрика)', 'Produkcja (fabryka)', 'factory', 'expense', 12),
  ('purchase', 'Purchase', 'Закупівля', 'Zakup', 'cart', 'expense', 13),
  ('materials', 'Materials', 'Матеріали', 'Materiały', 'box', 'expense', 14),
  ('customs', 'Customs', 'Митниця', 'Cło', 'stamp', 'expense', 15),
  ('vat_taxes', 'VAT & taxes', 'ПДВ і податки', 'VAT i podatki', 'percent', 'expense', 16),
  ('accounting', 'Accounting', 'Бухгалтерія', 'Księgowość', 'calculator', 'expense', 17),
  ('legal', 'Legal', 'Юридичні', 'Prawne', 'scale', 'expense', 18),
  ('bank_fees', 'Bank fees', 'Банківські комісії', 'Opłaty bankowe', 'bank', 'expense', 19),
  ('car', 'Car', 'Авто', 'Samochód', 'car', 'expense', 20),
  ('business_trips', 'Business trips', 'Відрядження', 'Delegacje', 'plane', 'expense', 21),
  ('recruitment', 'Recruitment', 'Найм', 'Rekrutacja', 'users', 'expense', 22),
  ('equipment', 'Equipment', 'Обладнання', 'Wyposażenie', 'tool', 'expense', 23),
  ('other', 'Other', 'Інше', 'Inne', 'dots', 'expense', 99),
  ('client_payment', 'Client payment', 'Оплата клієнта', 'Płatność klienta', 'coins', 'income', 1),
  ('other_income', 'Other income', 'Інший дохід', 'Inny przychód', 'plus', 'income', 99)
) as c (code, name_en, name_uk, name_pl, icon, kind, sort)
where o.code = 'warsaw'
on conflict (office_id, code) do nothing;

-- RLS and grants -------------------------------------------------------------------------------
do $$
declare t text;
begin
  foreach t in array array['fin_members', 'fin_access_log', 'fin_settings', 'fin_accounts', 'fin_people',
    'fin_categories', 'fin_projects', 'fin_project_lines', 'fin_month_closes', 'fin_cash_counts']
  loop
    execute format('alter table public.%I enable row level security', t);
    execute format('drop policy if exists %I on public.%I', t || '_api_runtime', t);
    execute format('create policy %I on public.%I for all to kolss_api using (true) with check (true)', t || '_api_runtime', t);
  end loop;
end $$;

grant select, insert, update, delete on public.fin_members to kolss_api;
grant select, insert on public.fin_access_log to kolss_api;
grant select, insert, update on public.fin_settings to kolss_api;
grant select, insert, update on public.fin_accounts to kolss_api;
grant select, insert, update on public.fin_people to kolss_api;
grant select, insert, update on public.fin_categories to kolss_api;
grant select, insert, update on public.fin_projects to kolss_api;
grant select, insert, update, delete on public.fin_project_lines to kolss_api;
grant select, insert, update on public.fin_month_closes to kolss_api;
grant select, insert on public.fin_cash_counts to kolss_api;

commit;
