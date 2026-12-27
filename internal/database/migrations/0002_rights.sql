-- +goose Up
-- The server and the Developer's commands read and write everything, except
-- that history and the names of Sites are only ever added to. Each table is
-- named, so that a new one has no rights until its migration gives them.

REVOKE ALL ON ALL TABLES IN SCHEMA public FROM edity_runtime, edity_command;

GRANT USAGE ON SCHEMA public TO edity_runtime, edity_command;

GRANT SELECT, INSERT, UPDATE, DELETE ON
 permission,
 actor_kind,
 actor,
 person,
 identity_account,
 organization,
 member,
 site,
 site_organization,
 permission_cap,
 site_access,
 grant_permission,
 organization_access,
 organization_grant_permission,
 publication
TO edity_runtime, edity_command;

GRANT SELECT, INSERT ON
 access_event,
 site_slug
TO edity_runtime, edity_command;
