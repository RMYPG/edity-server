-- PostgreSQL lets every role connect to a new database. CloudNativePG takes
-- that away when it creates one, and leaves it to the owner to say who may.
-- The database's name is the platform's to choose.

DO $$
BEGIN
	EXECUTE format('GRANT CONNECT ON DATABASE %I TO edity_runtime, edity_command', current_database());
END
$$;
