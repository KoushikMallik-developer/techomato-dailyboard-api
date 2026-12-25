-- Deleted accounts: a sign-in made before the delete must not bring the account back (its tokens stay valid for up to an hour).
CREATE TABLE deleted_users (
    uid text PRIMARY KEY,
    at  timestamptz NOT NULL DEFAULT now()
);
