-- CRM v2 projects: the project's own name (owner, 2026-12-04).
--
-- Create project used to rename the lead, because the popup's only name field was the lead's
-- contact name. A project now has its own optional name; when it is empty the CRM shows the
-- client's name as before. The lead keeps its name.
--
-- v1 impact: none (new nullable column).

begin;

alter table public.projects
  add column if not exists name text;

alter table public.projects
  drop constraint if exists projects_name_check;
alter table public.projects
  add constraint projects_name_check check (name is null or (btrim(name) <> '' and char_length(name) <= 200));

commit;
