-- What a deployment may have left on its agent: '' for nothing, 'tree' for files, 'started' for a process that may still run. It is cleared when a stop succeeds.
ALTER TABLE deployments ADD COLUMN agent_state TEXT NOT NULL DEFAULT '';
UPDATE deployments SET agent_state='started' WHERE assigned_agent_id != '' AND status IN ('building', 'deploying', 'running', 'stopping');
CREATE INDEX deployments_app_idx ON deployments(app_name, id);
