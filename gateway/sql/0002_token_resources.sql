CREATE TABLE token_resources (
  token_id TEXT NOT NULL REFERENCES tokens(id) ON DELETE CASCADE,
  device TEXT NOT NULL,
  resource TEXT NOT NULL,
  PRIMARY KEY (token_id, device, resource)
);
