-- Domains that the operator gave to an app, beside the subdomain that every app has. Each one leads to a single app, and they go when the app is released.
CREATE TABLE app_domains (
  domain TEXT PRIMARY KEY,
  app_name TEXT NOT NULL REFERENCES apps(name) ON DELETE CASCADE,
  created_at TEXT NOT NULL
);
CREATE INDEX app_domains_app_idx ON app_domains(app_name);
