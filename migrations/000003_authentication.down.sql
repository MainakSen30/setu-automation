-- Roll back P1.1c authentication tables only.
-- No CASCADE: an unexpected dependent object fails rollback instead of being
-- silently dropped. Dropping each table removes its indexes and constraints.
DROP TABLE email_verification_tokens;
DROP TABLE user_sessions;
