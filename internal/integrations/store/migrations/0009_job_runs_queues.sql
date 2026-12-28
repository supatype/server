-- A queue handler's runs are kept with the timed jobs': a third trigger, and what the batch held.
alter table integrations.job_runs add column detail jsonb;
alter table integrations.job_runs drop constraint job_runs_trigger_kind_check;
alter table integrations.job_runs add constraint job_runs_trigger_kind_check
  check (trigger_kind in ('timer', 'manual', 'queue'));
