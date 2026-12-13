-- What the trigger was paused against: a hash of the rebuild target at the moment it paused. A push
-- that changes the target changes the hash, which resumes the trigger on any replica and across
-- restarts. Null while not paused, or when paused by a build that did not record it.
alter table integrations.site_rebuild_state add column paused_target text;
