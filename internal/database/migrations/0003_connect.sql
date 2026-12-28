-- +goose Up
-- PostgreSQL lets every role connect to a new database. CloudNativePG,
-- from 1.31 on, takes that away when it creates one, and leaves it to the owner
-- to say who may.
-- The database's name is the platform's to choose.

-- +goose StatementBegin
DO $$
BEGIN
	EXECUTE format('GRANT CONNECT ON DATABASE %I TO edity_runtime, edity_command', current_database());
	-- PostgreSQL only warns when whoever grants has nothing to give.
	IF NOT has_database_privilege('edity_runtime', current_database(), 'CONNECT')
		OR NOT has_database_privilege('edity_command', current_database(), 'CONNECT') THEN
		RAISE EXCEPTION '% may not let other roles connect to %: it has to own the database', current_user, current_database();
	END IF;
END
$$;
-- +goose StatementEnd
