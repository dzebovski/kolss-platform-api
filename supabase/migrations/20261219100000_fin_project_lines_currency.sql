-- Finance portal: project budget lines get a currency, an editable EUR rate and a comment
-- (owner request 2026-12-19). `planned` stays the amount in the line's currency; every total
-- uses `planned_pln`. Existing lines are PLN with rate 1.

alter table public.fin_project_lines
  add column if not exists currency text not null default 'PLN' check (currency in ('PLN', 'EUR')),
  add column if not exists rate numeric(10,4) not null default 1 check (rate > 0),
  add column if not exists comment text check (comment is null or char_length(comment) <= 1000);

alter table public.fin_project_lines
  add column if not exists planned_pln numeric(14,2) generated always as (round(planned * rate, 2)) stored;

alter table public.fin_project_lines
  drop constraint if exists fin_project_lines_pln_rate_one;
alter table public.fin_project_lines
  add constraint fin_project_lines_pln_rate_one check (currency <> 'PLN' or rate = 1);
