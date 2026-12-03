-- A credential switch (Agent reinstall) increments this generation. Every
-- inbound Agent main connection and terminal session is bound to the
-- generation it authenticated under, so a reinstall can deterministically
-- evict every connection and session carrying an old identity.
ALTER TABLE servers
  ADD COLUMN IF NOT EXISTS credential_generation int8 NOT NULL DEFAULT 1;
