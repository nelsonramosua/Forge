-- The volume with the persistent data of an app. Volume numbers are random, so that a database restored from a backup never hands out one that a worker already has. agent_id is the only worker that may run versions with this data. used tells whether one of them has served, so that the data must exist.
CREATE TABLE app_data (
  app_name TEXT PRIMARY KEY,
  volume INTEGER NOT NULL UNIQUE,
  agent_id TEXT NOT NULL,
  used INTEGER NOT NULL DEFAULT 0
);
