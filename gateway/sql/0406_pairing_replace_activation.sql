-- A replacement credential is staged against the current node token until hello.
-- Keep only hashes in tokens; even a later collect must not invalidate an
-- already delivered credential before some node has proved possession.
ALTER TABLE tokens ADD COLUMN replaces_node_token_id TEXT REFERENCES tokens(id);
ALTER TABLE tokens ADD COLUMN replacement_pairing_id TEXT REFERENCES pairings(id);
CREATE INDEX tokens_replaces_node_token ON tokens(replaces_node_token_id) WHERE replaces_node_token_id IS NOT NULL;
