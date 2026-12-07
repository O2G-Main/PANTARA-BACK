CREATE TABLE IF NOT EXISTS organization_teams (
    organization_id TEXT NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
    division TEXT NOT NULL,
    name TEXT NOT NULL,
    created_at DATETIME NOT NULL,
    updated_at DATETIME NOT NULL,
    PRIMARY KEY (organization_id, division, name)
);

CREATE TABLE IF NOT EXISTS division_managers (
    organization_id TEXT NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
    division TEXT NOT NULL,
    manager_email TEXT NOT NULL DEFAULT '',
    updated_at DATETIME NOT NULL,
    PRIMARY KEY (organization_id, division)
);

CREATE TABLE IF NOT EXISTS project_canvases (
    organization_id TEXT NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
    project_id TEXT NOT NULL,
    schema_version INTEGER NOT NULL DEFAULT 1,
    revision INTEGER NOT NULL DEFAULT 0,
    elements_json TEXT NOT NULL DEFAULT '[]',
    updated_by TEXT NOT NULL DEFAULT '',
    updated_at TEXT NOT NULL,
    PRIMARY KEY (organization_id, project_id)
);

CREATE TABLE IF NOT EXISTS resolution_plans (
    organization_id TEXT NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
    id TEXT NOT NULL,
    task_id TEXT NOT NULL,
    creator_email TEXT NOT NULL,
    status TEXT NOT NULL,
    data_json TEXT NOT NULL,
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL,
    PRIMARY KEY (organization_id, id)
);

CREATE INDEX IF NOT EXISTS idx_resolution_plans_org_task ON resolution_plans (organization_id, task_id);
CREATE INDEX IF NOT EXISTS idx_resolution_plans_org_updated ON resolution_plans (organization_id, updated_at DESC);
