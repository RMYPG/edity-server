-- Edity's own access model: the tables, from a prototype.
--
-- Loaded in order on PostgreSQL 18.7 (PGlite) on 2026-12-25. The second and
-- third blocks change nothing in the first beyond adding three nullable or
-- defaulted columns, which is the point: later features are added, never
-- retrofitted. The migrations in edity-server replace this file as the source
-- of truth once ticket 05 is resolved.

-- ---------------------------------------------------------------------------
-- 1. First release
-- ---------------------------------------------------------------------------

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

-- ---------------------------------------------------------------------------
-- 2. Invitations (not in the first release)
-- ---------------------------------------------------------------------------

ALTER TABLE member ADD COLUMN invited_as text;
ALTER TABLE member ADD COLUMN accepted_as text;
ALTER TABLE organization ADD COLUMN revision bigint DEFAULT 0;

CREATE TABLE invitation(
 organization_id uuid NOT NULL REFERENCES organization,
 id uuid NOT NULL,
 created_by uuid NOT NULL REFERENCES actor,
 acting_org uuid NOT NULL REFERENCES organization,
 label text NOT NULL CHECK(btrim(label)<>''),
 email text CHECK(btrim(email)<>''),
 token_hash bytea UNIQUE CHECK(octet_length(token_hash)=32),
 recipient uuid REFERENCES person,
 signed_in_as text CHECK(btrim(signed_in_as)<>''),
 created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
 expires_at timestamptz NOT NULL CHECK(expires_at>created_at),
 PRIMARY KEY(organization_id,id),
 CHECK((token_hash IS NULL)=(recipient IS NOT NULL)
   AND (recipient IS NULL)=(signed_in_as IS NULL))
);

CREATE UNIQUE INDEX ON invitation(organization_id,lower(btrim(email)));

CREATE TABLE invitation_permission(
 organization_id uuid,
 invitation_id uuid,
 site_id uuid,
 permission text REFERENCES permission,
 PRIMARY KEY(organization_id,invitation_id,site_id,permission),
 FOREIGN KEY(organization_id,invitation_id)
   REFERENCES invitation ON DELETE CASCADE,
 FOREIGN KEY(organization_id,site_id)
   REFERENCES site_organization
);

CREATE TABLE invitation_organization_permission(
 organization_id uuid,
 invitation_id uuid,
 permission text REFERENCES permission,
 PRIMARY KEY(organization_id,invitation_id,permission),
 FOREIGN KEY(organization_id,invitation_id)
   REFERENCES invitation ON DELETE CASCADE
);

-- ---------------------------------------------------------------------------
-- 3. Later additions (not in the first release)
-- ---------------------------------------------------------------------------

INSERT INTO actor_kind VALUES ('automation');

INSERT INTO permission VALUES
 ('approve'),('publish_reviewed'),('image'),('link_target'),
 ('description'),('merge'),('preview'),('comment'),('export');

CREATE TABLE automation(
 id uuid PRIMARY KEY,
 kind text GENERATED ALWAYS AS ('automation') STORED,
 organization_id uuid NOT NULL REFERENCES organization,
 name text NOT NULL CHECK(btrim(name)<>''),
 FOREIGN KEY(id,kind) REFERENCES actor(id,kind),
 FOREIGN KEY(organization_id,id)
   REFERENCES member(organization_id,actor_id)
   ON DELETE CASCADE DEFERRABLE INITIALLY DEFERRED
);

CREATE TABLE access_token(
 id uuid PRIMARY KEY,
 actor_id uuid NOT NULL REFERENCES actor,
 secret_hash bytea UNIQUE NOT NULL CHECK(octet_length(secret_hash)=32),
 created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
 expires_at timestamptz NOT NULL CHECK(expires_at>created_at),
 revoked_at timestamptz
);

CREATE TABLE access_token_permission(
 token_id uuid REFERENCES access_token ON DELETE CASCADE,
 organization_id uuid,
 member_id uuid,
 site_id uuid,
 permission text REFERENCES permission,
 PRIMARY KEY(token_id,organization_id,member_id,site_id,permission),
 FOREIGN KEY(organization_id,member_id)
   REFERENCES member ON DELETE CASCADE,
 FOREIGN KEY(organization_id,site_id)
   REFERENCES site_organization ON DELETE CASCADE
);

CREATE TABLE collaboration_invitation(
 id uuid PRIMARY KEY,
 site_id uuid NOT NULL,
 owner_id uuid NOT NULL,
 owner_role text GENERATED ALWAYS AS ('owner') STORED,
 created_by uuid NOT NULL REFERENCES actor,
 acting_org uuid NOT NULL REFERENCES organization,
 email text NOT NULL CHECK(btrim(email)<>''),
 label text NOT NULL CHECK(btrim(label)<>''),
 token_hash bytea UNIQUE NOT NULL CHECK(octet_length(token_hash)=32),
 created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
 expires_at timestamptz NOT NULL CHECK(expires_at>created_at),
 FOREIGN KEY(owner_id,site_id,owner_role)
   REFERENCES site_organization(organization_id,site_id,role)
);

CREATE TABLE invitation_cap(
 invitation_id uuid REFERENCES collaboration_invitation ON DELETE CASCADE,
 permission text REFERENCES permission,
 PRIMARY KEY(invitation_id,permission)
);
