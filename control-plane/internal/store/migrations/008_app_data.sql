-- The volume with the persistent data of an app. Volume numbers are random, so that a database restored from a backup never hands out one that a worker already has. agent_id is the worker that holds the data, or '' until a version that uses it has served.
CREATE TABLE app_data (
  app_name TEXT PRIMARY KEY,
  volume INTEGER NOT NULL UNIQUE,
  agent_id TEXT NOT NULL DEFAULT ''
);
