INSERT INTO authorization_permission_sets (id, key, grants, revision, created_at, updated_at)
VALUES (
  'legacy-role', 'legacy-role', json_quote('[{"resource":{"type":"user","id":"u-2"},"actions":[{"action":"read"}]},{"resource":{"type":"user","id":"u-1"},"actions":[{"action":"read"}]},{"resource":{"type":"settings","id":"notification"},"actions":[{"action":"read","policy":{"mode":"old"}}]},{"resource":{"type":"settings","id":"config.application"},"actions":[{"action":"read"}]},{"resource":{"type":"settings","id":"authorization.permission-sets"},"actions":[{"action":"read"}]},{"resource":{"type":"settings","id":"agents.mcp"},"actions":[{"action":"use"},{"action":"manage"}]}]'),
  'legacy', '2026-12-10T01:00:00.000Z', '2026-12-10T01:00:00.000Z'
);
INSERT INTO apikey (id, key, reference_id, permissions, metadata, created_at, updated_at)
VALUES (
  'legacy-key', 'local-synthetic-key-hash', 'reference',
  '{"$v":"2","grants":[{"resource":{"type":"user","id":"*"},"actions":[{"action":"read"},{"action":"update"}]},{"resource":{"type":"page","id":"file-storage"},"actions":[{"action":"access"}]},{"resource":{"type":"settings","id":"agents.mcp"},"actions":[{"action":"use"}]},{"resource":{"type":"resource","id":"agents.mcpClient"},"actions":[{"action":"use"}]}],"objects":{"agents.mcp":["a","b"],"agents.mcpClient":["b","c"]}}',
  '{"unknown":"preserved","permissions":{"grants":[{"resource":{"type":"settings","id":"agents.mcp"},"actions":[{"action":"use"}]}]}}',
  '2026-12-10T01:00:00.000Z', '2026-12-10T01:00:00.000Z'
);
INSERT INTO api_key_system_keys (identity_id, key_id, import_request, created_at, updated_at)
VALUES (
  'actual', 'legacy-key', '{"grants":["[\"settings\",\"agents.mcp\",\"use\",null]","[\"settings\",\"authorization.permission-sets\",\"read\",null]"],"objects":{"agents.mcp":["b"]}}',
  '2026-12-10T01:00:00.000Z', '2026-12-10T01:00:00.000Z'
);
INSERT INTO authorization_permission_sets (id, key, grants, revision, created_at, updated_at)
VALUES (
  'actual-role', 'system-key-actual', json_quote('[{"resource":{"type":"settings","id":"agents.mcp"},"actions":[{"action":"use"}]},{"resource":{"type":"page","id":"settings.agents"},"actions":[{"action":"access"}]}]'),
  'legacy', '2026-12-10T01:00:00.000Z', '2026-12-10T01:00:00.000Z'
);
INSERT INTO authorization_default_access_rules (id, key, resource_type, resource_id, actions, created_at, updated_at)
VALUES (
  'legacy-rule', 'legacy-rule', 'user', '*', json_quote('[{"action":"read","scopeKey":"users","policy":{"type":"all"}},{"action":"update","scopeKey":"user"}]'),
  '2026-12-10T01:00:00.000Z', '2026-12-10T01:00:00.000Z'
);
INSERT INTO ag_agents (id, name, owner_user_id, actions, created_at, updated_at)
SELECT 'legacy-agent', 'Legacy agent', id, json_quote('["user/read","user/update","agents.agents/edit.related","agents.mcp/use","external/op"]'),
  '2026-12-10T01:00:00.000Z', '2026-12-10T01:00:00.000Z' FROM user WHERE email = 'fixture-admin@example.test';
INSERT INTO ag_model_usage (id, purpose, source, model_service, model, created_at)
VALUES ('legacy-usage', 'chat', 'test', 'fixture', 'fixture','2026-12-10T01:00:00+05:00');
UPDATE user SET disabled_at = '2026-12-10T01:00:00.000Z' WHERE email = 'fixture-admin@example.test';
