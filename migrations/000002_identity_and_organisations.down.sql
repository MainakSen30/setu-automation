-- Roll back P1.1b identity and organisation schema only.
-- No CASCADE: an unexpected dependent object fails the rollback instead of
-- being silently dropped. Dropping the tables removes their indexes and
-- triggers; the trigger function is dropped explicitly afterwards.
DROP TABLE organisation_memberships;
DROP TABLE organisations;
DROP TABLE users;
DROP FUNCTION setu_assert_organisation_has_active_owner();
