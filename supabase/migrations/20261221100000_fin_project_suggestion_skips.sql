-- Finance portal: "Skip" in a project's "Maybe belongs to this project" list (owner request
-- 2026-12-21). One row = this entry is not offered to this project again, for every user.
-- Removing the row (restore) offers it again. Rows go away with their project or entry.

begin;

create table if not exists public.fin_project_suggestion_skips (
  project_id uuid not null references public.fin_projects(id) on delete cascade,
  entry_id uuid not null references public.fin_entries(id) on delete cascade,
  office_id uuid not null references public.offices (id) on delete cascade,
  skipped_by uuid references public.profiles (id),
  created_at timestamptz not null default now(),
  primary key (project_id, entry_id)
);

create index if not exists fin_project_suggestion_skips_entry_idx
  on public.fin_project_suggestion_skips (entry_id);

alter table public.fin_project_suggestion_skips enable row level security;
drop policy if exists fin_project_suggestion_skips_api_runtime on public.fin_project_suggestion_skips;
create policy fin_project_suggestion_skips_api_runtime on public.fin_project_suggestion_skips
  for all to kolss_api using (true) with check (true);

grant select, insert, delete on public.fin_project_suggestion_skips to kolss_api;

commit;
