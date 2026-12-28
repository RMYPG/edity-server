-- +goose Up
CREATE TABLE permission(
 name text PRIMARY KEY CHECK(name<>'')
);
INSERT INTO permission VALUES ('view'),('edit'),('publish');

CREATE TABLE actor_kind(name text PRIMARY KEY);
INSERT INTO actor_kind VALUES ('person'),('system');

CREATE TABLE actor(
 id uuid PRIMARY KEY,
 kind text NOT NULL REFERENCES actor_kind,
 disabled boolean NOT NULL DEFAULT false,
 UNIQUE(id,kind)
);
INSERT INTO actor(id,kind)
 VALUES ('00000000-0000-4000-8000-000000000001','system');

CREATE TABLE person(
 id uuid PRIMARY KEY,
 kind text GENERATED ALWAYS AS ('person') STORED,
 display_name text CHECK(btrim(display_name)<>'' AND display_name NOT LIKE '%@%'),
 deleted_at timestamptz,
 session_epoch bigint NOT NULL DEFAULT 0,
 CHECK((display_name IS NULL)=(deleted_at IS NOT NULL)),
 FOREIGN KEY(id,kind) REFERENCES actor(id,kind)
);

CREATE TABLE identity_account(
 id uuid PRIMARY KEY,
 issuer text NOT NULL CHECK(issuer<>''),
 subject text NOT NULL CHECK(subject<>''),
 person_id uuid NOT NULL REFERENCES person,
 UNIQUE(issuer,subject)
);
CREATE INDEX ON identity_account(person_id);

CREATE TABLE organization(
 id uuid PRIMARY KEY,
 name text NOT NULL CHECK(btrim(name)<>''),
 paused_at timestamptz,
 closed_at timestamptz
);

CREATE TABLE member(
 organization_id uuid NOT NULL REFERENCES organization,
 id uuid NOT NULL,
 actor_id uuid NOT NULL REFERENCES actor,
 role text NOT NULL DEFAULT 'member'
   CHECK(role IN ('member','administrator')),
 PRIMARY KEY(organization_id,id),
 UNIQUE(organization_id,actor_id)
);
CREATE INDEX ON member(actor_id);

CREATE TABLE site(
 id uuid PRIMARY KEY,
 slug text UNIQUE NOT NULL CHECK(btrim(slug)<>''),
 owner_id uuid NOT NULL REFERENCES organization,
 paused_at timestamptz,
 retired_at timestamptz,
 owner_role text GENERATED ALWAYS AS ('owner') STORED
);

CREATE TABLE site_slug(
 slug text PRIMARY KEY,
 site_id uuid NOT NULL REFERENCES site,
 UNIQUE(slug,site_id)
);

ALTER TABLE site ADD FOREIGN KEY(slug,id)
 REFERENCES site_slug(slug,site_id)
 DEFERRABLE INITIALLY DEFERRED;

CREATE TABLE site_organization(
 organization_id uuid NOT NULL REFERENCES organization,
 site_id uuid NOT NULL REFERENCES site,
 role text NOT NULL CHECK(role IN ('owner','collaborator')),
 ends_at timestamptz CHECK(role='collaborator' OR ends_at IS NULL),
 PRIMARY KEY(organization_id,site_id),
 UNIQUE(organization_id,site_id,role)
);

CREATE UNIQUE INDEX one_owner ON site_organization(site_id)
 WHERE role='owner';

ALTER TABLE site ADD FOREIGN KEY(owner_id,id,owner_role)
 REFERENCES site_organization(organization_id,site_id,role)
 DEFERRABLE INITIALLY DEFERRED;

CREATE TABLE permission_cap(
 organization_id uuid NOT NULL,
 site_id uuid NOT NULL,
 role text GENERATED ALWAYS AS ('collaborator') STORED,
 permission text NOT NULL REFERENCES permission,
 PRIMARY KEY(organization_id,site_id,permission),
 FOREIGN KEY(organization_id,site_id,role)
   REFERENCES site_organization(organization_id,site_id,role)
   ON DELETE CASCADE
);

CREATE TABLE site_access(
 id uuid PRIMARY KEY,
 organization_id uuid NOT NULL,
 site_id uuid NOT NULL,
 member_id uuid NOT NULL,
 given_by uuid NOT NULL REFERENCES actor,
 given_at timestamptz NOT NULL DEFAULT clock_timestamp(),
 ends_at timestamptz CHECK(ends_at>given_at),
 FOREIGN KEY(organization_id,member_id)
   REFERENCES member ON DELETE CASCADE,
 FOREIGN KEY(organization_id,site_id)
   REFERENCES site_organization ON DELETE CASCADE
);
CREATE INDEX ON site_access(organization_id,member_id);

CREATE TABLE grant_permission(
 grant_id uuid REFERENCES site_access ON DELETE CASCADE,
 permission text REFERENCES permission,
 PRIMARY KEY(grant_id,permission)
);

CREATE TABLE organization_access(
 id uuid PRIMARY KEY,
 organization_id uuid NOT NULL,
 member_id uuid NOT NULL,
 given_by uuid NOT NULL REFERENCES actor,
 given_at timestamptz NOT NULL DEFAULT clock_timestamp(),
 ends_at timestamptz CHECK(ends_at>given_at),
 FOREIGN KEY(organization_id,member_id)
   REFERENCES member ON DELETE CASCADE
);
CREATE INDEX ON organization_access(organization_id,member_id);

CREATE TABLE organization_grant_permission(
 grant_id uuid REFERENCES organization_access ON DELETE CASCADE,
 permission text REFERENCES permission,
 PRIMARY KEY(grant_id,permission)
);

CREATE TABLE access_event(
 seq bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
 happened_at timestamptz NOT NULL DEFAULT clock_timestamp(),
 action text NOT NULL CHECK(action<>''),
 actor_id uuid NOT NULL REFERENCES actor,
 acting_org uuid REFERENCES organization,
 member_id uuid,
 credential_id uuid,
 affected uuid REFERENCES actor,
 site_id uuid REFERENCES site,
 other_org uuid REFERENCES organization,
 object_id uuid,
 before_state jsonb NOT NULL,
 after_state jsonb NOT NULL,
 developer boolean NOT NULL DEFAULT false,
 reason text,
 CHECK(NOT developer OR (reason IS NOT NULL AND btrim(reason)<>''))
);

CREATE TABLE publication(
 id uuid PRIMARY KEY,
 site_id uuid NOT NULL REFERENCES site,
 actor_id uuid NOT NULL REFERENCES actor,
 acting_org uuid NOT NULL REFERENCES organization,
 member_id uuid,
 credential_id uuid,
 started_at timestamptz NOT NULL DEFAULT clock_timestamp(),
 start_event bigint UNIQUE NOT NULL REFERENCES access_event,
 commit_sha text CHECK(commit_sha<>''),
 version text NOT NULL,
 landed_at timestamptz,
 failed_at timestamptz,
 CHECK(landed_at IS NULL OR (failed_at IS NULL AND commit_sha IS NOT NULL)),
 UNIQUE(site_id,commit_sha)
);

