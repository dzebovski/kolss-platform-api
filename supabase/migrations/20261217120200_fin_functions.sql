-- Finance portal (F1): computed balances and report helpers. Nothing is stored (brief FB0 §1).
--
-- fin_entry_effects: one row per (entry, account) with the signed PLN effect of a non-deleted entry:
--   to_account   +amount_pln
--   from_account −amount_pln (adjustment: adj_sign × amount_pln)
-- Owner accounts therefore go negative by what the owner has put in; Credit goes negative by what
-- was spent on credit.

begin;

create or replace view public.fin_entry_effects with (security_invoker = true) as
  select e.id as entry_id, e.office_id, e.occurred_on, e.type, e.to_account_id as account_id,
         e.amount_pln as delta_pln
  from public.fin_entries e
  where e.deleted_at is null and e.to_account_id is not null
  union all
  select e.id, e.office_id, e.occurred_on, e.type, e.from_account_id,
         case when e.type = 'adjustment' then e.adj_sign * e.amount_pln else -e.amount_pln end
  from public.fin_entries e
  where e.deleted_at is null and e.from_account_id is not null;

-- Balance of every account of an office as of a date (inclusive).
create or replace function public.fin_balances(p_office uuid, p_as_of date)
returns table (account_id uuid, code text, kind text, name text, is_active boolean, sort smallint, balance_pln numeric)
language sql stable as $$
  select a.id, a.code, a.kind, a.name, a.is_active, a.sort,
         coalesce((select sum(x.delta_pln) from public.fin_entry_effects x
                   where x.account_id = a.id and x.occurred_on <= p_as_of), 0)::numeric(14,2)
  from public.fin_accounts a
  where a.office_id = p_office
  order by a.sort, a.name
$$;

-- Owners' money: direct contributions + expenses paid from an owner account, per person and month.
-- amount_eur: EUR entries keep the original amount; PLN entries are converted at the office rate.
create or replace function public.fin_owner_contributions(p_office uuid, p_from date, p_to date)
returns table (account_id uuid, account_code text, person_id uuid, person_name text, month date,
               kind text, amount_pln numeric, amount_eur numeric)
language sql stable as $$
  select a.id, a.code, p.id, p.name, date_trunc('month', e.occurred_on)::date, e.type,
         sum(e.amount_pln)::numeric(14,2),
         sum(case when e.currency = 'EUR' then e.amount
                  else e.amount_pln / coalesce(s.eur_rate, 4.44) end)::numeric(14,2)
  from public.fin_entries e
  join public.fin_accounts a on a.id = e.from_account_id and a.kind = 'owner'
  left join public.fin_people p on p.id = e.person_id
  left join public.fin_settings s on s.office_id = e.office_id
  where e.office_id = p_office and e.deleted_at is null
    and e.type in ('contribution', 'expense')
    and e.occurred_on between p_from and p_to
  group by a.id, a.code, p.id, p.name, date_trunc('month', e.occurred_on), e.type
$$;

-- Spending: expenses per category × month × source account.
create or replace function public.fin_spending(p_office uuid, p_from date, p_to date)
returns table (category_id uuid, month date, from_account_id uuid, amount_pln numeric, entries bigint)
language sql stable as $$
  select e.category_id, date_trunc('month', e.occurred_on)::date, e.from_account_id,
         sum(e.amount_pln)::numeric(14,2), count(*)
  from public.fin_entries e
  where e.office_id = p_office and e.deleted_at is null and e.type = 'expense'
    and e.occurred_on between p_from and p_to
  group by e.category_id, date_trunc('month', e.occurred_on), e.from_account_id
$$;

-- Salaries: Salary / Contractor expenses per person × "for period" (falls back to the entry month).
create or replace function public.fin_salaries(p_office uuid, p_from date, p_to date)
returns table (person_id uuid, period date, category_code text, paid_pln numeric, entries bigint)
language sql stable as $$
  select e.person_id, coalesce(e.for_period, date_trunc('month', e.occurred_on)::date), c.code,
         sum(e.amount_pln)::numeric(14,2), count(*)
  from public.fin_entries e
  join public.fin_categories c on c.id = e.category_id and c.code in ('salary', 'contractor')
  where e.office_id = p_office and e.deleted_at is null and e.type = 'expense'
    and coalesce(e.for_period, date_trunc('month', e.occurred_on)::date) between date_trunc('month', p_from)::date and p_to
  group by e.person_id, coalesce(e.for_period, date_trunc('month', e.occurred_on)::date), c.code
$$;

-- Project totals: received (income), spent (expenses), last movement. Null dates = all time.
create or replace function public.fin_project_totals(p_office uuid, p_from date, p_to date)
returns table (project_id uuid, received_pln numeric, spent_pln numeric, last_entry_on date, entries bigint)
language sql stable as $$
  select e.project_id,
         coalesce(sum(e.amount_pln) filter (where e.type = 'income'), 0)::numeric(14,2),
         coalesce(sum(e.amount_pln) filter (where e.type = 'expense'), 0)::numeric(14,2),
         max(e.occurred_on), count(*)
  from public.fin_entries e
  where e.office_id = p_office and e.deleted_at is null and e.project_id is not null
    and (p_from is null or e.occurred_on >= p_from) and (p_to is null or e.occurred_on <= p_to)
  group by e.project_id
$$;

create or replace function public.fin_project_line_totals(p_project uuid)
returns table (project_line_id uuid, spent_pln numeric, entries bigint)
language sql stable as $$
  select e.project_line_id, sum(e.amount_pln)::numeric(14,2), count(*)
  from public.fin_entries e
  where e.project_id = p_project and e.deleted_at is null and e.type = 'expense' and e.project_line_id is not null
  group by e.project_line_id
$$;

-- Cashflow: opening / in / out / closing per account per month (out is positive).
create or replace function public.fin_cashflow(p_office uuid, p_from date, p_to date)
returns table (account_id uuid, month date, opening_pln numeric, in_pln numeric, out_pln numeric, closing_pln numeric)
language sql stable as $$
  with months as (
    select generate_series(date_trunc('month', p_from), date_trunc('month', p_to), interval '1 month')::date as month
  )
  select a.id, m.month,
         o.opening::numeric(14,2), f.inflow::numeric(14,2), f.outflow::numeric(14,2),
         (o.opening + f.inflow - f.outflow)::numeric(14,2)
  from public.fin_accounts a
  cross join months m
  cross join lateral (
    select coalesce(sum(x.delta_pln), 0) as opening from public.fin_entry_effects x
    where x.account_id = a.id and x.occurred_on < m.month
  ) o
  cross join lateral (
    select coalesce(sum(x.delta_pln) filter (where x.delta_pln > 0), 0) as inflow,
           coalesce(-sum(x.delta_pln) filter (where x.delta_pln < 0), 0) as outflow
    from public.fin_entry_effects x
    where x.account_id = a.id and x.occurred_on >= m.month and x.occurred_on < (m.month + interval '1 month')::date
  ) f
  where a.office_id = p_office
$$;

-- Only the API reads these (RLS would hide the rows from anon/authenticated anyway).
revoke all on public.fin_entry_effects from public, anon, authenticated;
revoke execute on function public.fin_balances(uuid, date), public.fin_owner_contributions(uuid, date, date),
  public.fin_spending(uuid, date, date), public.fin_salaries(uuid, date, date),
  public.fin_project_totals(uuid, date, date), public.fin_project_line_totals(uuid),
  public.fin_cashflow(uuid, date, date) from public, anon, authenticated;

grant select on public.fin_entry_effects to kolss_api;
grant execute on function public.fin_balances(uuid, date) to kolss_api;
grant execute on function public.fin_owner_contributions(uuid, date, date) to kolss_api;
grant execute on function public.fin_spending(uuid, date, date) to kolss_api;
grant execute on function public.fin_salaries(uuid, date, date) to kolss_api;
grant execute on function public.fin_project_totals(uuid, date, date) to kolss_api;
grant execute on function public.fin_project_line_totals(uuid) to kolss_api;
grant execute on function public.fin_cashflow(uuid, date, date) to kolss_api;

commit;
