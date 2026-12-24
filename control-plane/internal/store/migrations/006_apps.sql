-- An app name, which is also its subdomain, belongs to the first repository that uses it.
CREATE TABLE IF NOT EXISTS apps (
  name TEXT PRIMARY KEY,
  repo_full_name TEXT NOT NULL COLLATE NOCASE,
  created_at TEXT NOT NULL
);

-- One row per signed webhook body that created a deployment, so that a copy of it does nothing.
CREATE TABLE IF NOT EXISTS webhook_deliveries (
  body_sha256 TEXT PRIMARY KEY,
  deployment_id INTEGER NOT NULL REFERENCES deployments(id) ON DELETE CASCADE
);
