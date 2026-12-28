-- P1.1b: Identity, organisations and organisation memberships.
--
-- Requires PostgreSQL 18+ for native uuidv7() UUID generation. No extension
-- is needed.
--
-- Identity is global (users); access is organisation-scoped through
-- organisation_memberships. Tenant-owned tables added later must carry
-- organisation_id NOT NULL and reference tenant rows with composite foreign
-- keys against (organisation_id, id) unique keys such as
-- organisation_memberships_organisation_id_id_key.
--
-- An organisation must have at least one active owner. This is enforced at
-- transaction commit by deferred constraint triggers, so an organisation and
-- its first active owner membership must be inserted in the same transaction.
-- Concurrent changes removing the last active owners are serialised by locking
-- the organisation row inside the deferred trigger.

CREATE TABLE users (
    id uuid PRIMARY KEY DEFAULT uuidv7(),
    email text NOT NULL,
    display_name text NOT NULL,
    password_hash text,
    status text NOT NULL DEFAULT 'pending_verification',
    email_verified_at timestamptz,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT users_email_check CHECK (
        email = btrim(email)
        AND char_length(email) <= 254
        AND email ~ '^[^[:space:]@]+@[^[:space:]@]+$'
    ),
    CONSTRAINT users_display_name_check CHECK (btrim(display_name) <> ''),
    CONSTRAINT users_password_hash_check CHECK (password_hash IS NULL OR password_hash <> ''),
    CONSTRAINT users_status_check CHECK (
        status IN ('pending_verification', 'active', 'suspended', 'disabled')
    ),
    CONSTRAINT users_email_verified_at_check CHECK (
        email_verified_at IS NULL OR email_verified_at >= created_at
    ),
    CONSTRAINT users_pending_verification_check CHECK (
        status <> 'pending_verification' OR email_verified_at IS NULL
    ),
    CONSTRAINT users_timestamps_check CHECK (updated_at >= created_at)
);

-- Case-insensitive uniqueness without rewriting the stored address: email keeps
-- the value supplied (case preserved), and uniqueness uses lower(email).
CREATE UNIQUE INDEX users_email_lower_key ON users (lower(email));

CREATE TABLE organisations (
    id uuid PRIMARY KEY DEFAULT uuidv7(),
    name text NOT NULL,
    slug text NOT NULL,
    status text NOT NULL DEFAULT 'active',
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT organisations_name_check CHECK (btrim(name) <> ''),
    CONSTRAINT organisations_slug_format_check CHECK (
        char_length(slug) BETWEEN 3 AND 63
        AND slug ~ '^[a-z0-9]+(-[a-z0-9]+)*$'
    ),
    CONSTRAINT organisations_status_check CHECK (
        status IN ('active', 'suspended', 'disabled')
    ),
    CONSTRAINT organisations_timestamps_check CHECK (updated_at >= created_at),
    CONSTRAINT organisations_slug_key UNIQUE (slug)
);

CREATE TABLE organisation_memberships (
    id uuid PRIMARY KEY DEFAULT uuidv7(),
    organisation_id uuid NOT NULL,
    user_id uuid NOT NULL,
    role text NOT NULL,
    status text NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT organisation_memberships_role_check CHECK (
        role IN ('owner', 'admin', 'member')
    ),
    CONSTRAINT organisation_memberships_status_check CHECK (
        status IN ('active', 'invited', 'suspended')
    ),
    CONSTRAINT organisation_memberships_timestamps_check CHECK (
        updated_at >= created_at
    ),
    CONSTRAINT organisation_memberships_organisation_id_user_id_key
        UNIQUE (organisation_id, user_id),
    -- Composite uniqueness anchor for future tenant-scoped foreign keys:
    -- (organisation_id, membership_id) REFERENCES organisation_memberships (organisation_id, id).
    CONSTRAINT organisation_memberships_organisation_id_id_key
        UNIQUE (organisation_id, id),
    CONSTRAINT organisation_memberships_organisation_id_fkey
        FOREIGN KEY (organisation_id) REFERENCES organisations (id) ON DELETE RESTRICT,
    CONSTRAINT organisation_memberships_user_id_fkey
        FOREIGN KEY (user_id) REFERENCES users (id) ON DELETE RESTRICT
);

-- "Which organisations does this user belong to?"
CREATE INDEX organisation_memberships_user_id_idx
    ON organisation_memberships (user_id);

-- Supports ownership checks by the deferred trigger and owner lookups.
CREATE INDEX organisation_memberships_active_owners_idx
    ON organisation_memberships (organisation_id)
    WHERE role = 'owner' AND status = 'active';

CREATE FUNCTION setu_assert_organisation_has_active_owner() RETURNS trigger
LANGUAGE plpgsql
AS $$
DECLARE
    org_ids uuid[];
    org_id uuid;
BEGIN
    IF TG_TABLE_NAME = 'organisations' THEN
        org_ids := ARRAY[NEW.id];
    ELSIF TG_OP = 'INSERT' THEN
        org_ids := ARRAY[NEW.organisation_id];
    ELSIF TG_OP = 'DELETE' THEN
        org_ids := ARRAY[OLD.organisation_id];
    ELSE
        org_ids := ARRAY[OLD.organisation_id, NEW.organisation_id];
    END IF;

    FOR org_id IN
        SELECT DISTINCT t.candidate_id
        FROM unnest(org_ids) AS t(candidate_id)
        ORDER BY t.candidate_id
    LOOP
        -- Serialise concurrent last-owner changes for the same organisation.
        PERFORM 1
        FROM organisations
        WHERE id = org_id
        FOR UPDATE;
        IF NOT FOUND THEN
            -- Organisation was deleted in the same transaction.
            CONTINUE;
        END IF;

        IF NOT EXISTS (
            SELECT 1
            FROM organisation_memberships
            WHERE organisation_id = org_id
              AND role = 'owner'
              AND status = 'active'
        ) THEN
            RAISE EXCEPTION 'organisation % must have at least one active owner', org_id
                USING ERRCODE = 'check_violation';
        END IF;
    END LOOP;

    RETURN NULL;
END;
$$;

CREATE CONSTRAINT TRIGGER organisations_require_active_owner
    AFTER INSERT ON organisations
    DEFERRABLE INITIALLY DEFERRED
    FOR EACH ROW
    EXECUTE FUNCTION setu_assert_organisation_has_active_owner();

CREATE CONSTRAINT TRIGGER organisation_memberships_require_active_owner
    AFTER INSERT OR UPDATE OR DELETE ON organisation_memberships
    DEFERRABLE INITIALLY DEFERRED
    FOR EACH ROW
    EXECUTE FUNCTION setu_assert_organisation_has_active_owner();
