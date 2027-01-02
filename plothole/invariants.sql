-- name: an_admin_stays
-- Someone can always log into the dashboard once there was an admin.
SELECT o.name FROM pre.users o WHERE o.role = 'admin' AND NOT EXISTS (SELECT 1 FROM users WHERE role = 'admin');

-- name: global_users_have_no_list
SELECT r.user FROM user_repos r JOIN users u ON u.name = r.user WHERE u.global = 1;

-- name: new_secret_logs_out
-- A changed password or a demotion ends the sessions opened before it.
SELECT s.id_hash FROM sessions s
JOIN pre.sessions os ON os.id_hash = s.id_hash
JOIN users u ON u.name = s.user JOIN pre.users o ON o.name = u.name
WHERE u.secret <> o.secret OR (o.role = 'admin' AND u.role <> 'admin');

-- name: one_pending_release
SELECT max(id) FROM releases WHERE status = 'pending' GROUP BY project, repo, tag HAVING count(*) > 1;

-- name: a_decision_is_final
-- Only a pending release is decided; only an approved one fails.
SELECT r.id FROM releases r JOIN pre.releases o ON o.id = r.id
WHERE o.status <> r.status AND NOT (o.status = 'pending' AND r.status <> 'failed') AND NOT (o.status = 'approved' AND r.status = 'failed');

-- name: no_schedule_after_the_decision
SELECT id FROM releases WHERE status <> 'pending' AND approve_at <> 0;

-- name: pending_is_the_newest_push
-- A push waits only while no newer one of its tag exists: an old image is never approved over a new one.
SELECT r.id FROM releases r WHERE r.status = 'pending' AND EXISTS (SELECT 1 FROM releases n WHERE n.project = r.project AND n.repo = r.repo AND n.tag = r.tag AND n.id > r.id);

-- name: audited_users
-- Every change of a user is in the audit log.
SELECT u.name FROM users u JOIN pre.users o ON o.name = u.name
WHERE (u.secret <> o.secret OR u.role <> o.role OR u.global <> o.global) AND (SELECT count(*) FROM audit_log WHERE tbl = 'users') = (SELECT count(*) FROM pre.audit_log WHERE tbl = 'users');

-- name: no_secret_in_the_audit
SELECT a.id FROM audit_log a JOIN users u ON instr(a.detail || a.key, u.secret) > 0;

-- cover: two_admins
-- for: an_admin_stays
SELECT max(name) FROM users WHERE role = 'admin' HAVING count(*) > 1;

-- cover: failed_release
-- for: a_decision_is_final
SELECT id FROM releases WHERE status = 'failed';

-- leaves: a_push_can_be_decided
-- by: store.Approve, store.Reject
SELECT id FROM releases WHERE status = 'pending';
