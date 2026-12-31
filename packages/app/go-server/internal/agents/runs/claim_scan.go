package runs

import (
	"context"
	"database/sql"
	"time"

	"nocobase.local/server/internal/agents/host"
	"nocobase.local/server/internal/database"
)

const pollTimeout = 25 * time.Second
const claimPageSize = 50
const claimPageLimit = 3

type claimScan struct {
	pages int
	full  bool
}

func claim(ctx context.Context, h *host.Host, runnerID string, request claimRequest) (object, error) {
	var scan claimScan
	return scan.poll(ctx, h, runnerID, request)
}

func notifyQueue(h *host.Host, available string) {
	if available != "" {
		if at, err := time.Parse(time.RFC3339Nano, available); err == nil && at.After(time.Now()) {
			if wake := at.Add(time.Second); time.Until(wake) < pollTimeout {
				h.Work.NotifyAt(wake)
			}
			return
		}
	}
	h.Work.Notify()
}

// Schedule one wake for already committed back-offs, including work queued before a restart.
func waitForQueue(ctx context.Context, h *host.Host, change <-chan struct{}, start, deadline time.Time) error {
	if time.Now().Before(deadline) {
		var due database.UTCDateTime
		since, until := database.UTCDateTime(timestamp(start)), database.UTCDateTime(timestamp(deadline))
		err := h.DB.QueryRowContext(ctx, `SELECT LEAST(
   (SELECT MIN(available_at) FROM ag_runs WHERE status='queued' AND available_at>=? AND available_at<?),
   (SELECT MIN(available_at) FROM ag_jobs WHERE status='queued' AND available_at>=? AND available_at<?))`, since, until, since, until).Scan(&due)
		if err != nil {
			return err
		}
		if due != "" {
			at, err := time.Parse(time.RFC3339Nano, string(due))
			if err != nil {
				return err
			}
			if wake := at.Add(time.Second); wake.Before(deadline) {
				deadline = wake
			}
		}
	}
	return h.Work.Wait(ctx, change, deadline)
}

func runnerCapacity(ctx context.Context, c connection, runner object) (int, map[string]int, error) {
	rows, err := query(ctx, c, `SELECT "tool",COUNT(*) AS "total" FROM "ag_runs" WHERE "runner_id"=? AND "status" IN ('dispatched','running') GROUP BY "tool"`, runner["id"])
	if err != nil {
		return 0, nil, err
	}
	var jobs int
	if err := c.QueryRowContext(ctx, `SELECT COUNT(*) FROM "ag_jobs" WHERE "runner_id"=? AND "status" IN ('dispatched','running')`, runner["id"]).Scan(&jobs); err != nil {
		return 0, nil, err
	}
	free := number(runner["slots"]) - jobs
	used := make(map[string]int, len(rows))
	for _, row := range rows {
		n := number(row["total"])
		used[text(row["tool"])] = n
		free -= n
	}
	return free, used, nil
}

func claimPace(runner, run object, tool string, occupied int, now time.Time, bound bool) time.Duration {
	limit := number(runner["slots"])
	if slot, ok := obj(runner["tool_slots"])[tool]; ok {
		limit = min(limit, number(slot))
	}
	if limit <= 0 {
		return 0
	}
	load := obj(obj(runner["load"])[tool])
	used := max(occupied, number(load["slots"])-number(load["free"]))
	delay := time.Second * time.Duration(min(used, limit)) / time.Duration(limit)
	if !bound && run["runner_pin_id"] == nil {
		switch run["runner_preference"] {
		case "team":
			if runner["trust"] != "team" {
				delay += time.Second
			}
		case "personal":
			if runner["trust"] == "team" && len(array(run["team_only_variables"])) == 0 {
				delay += time.Second
			}
		}
	}
	if delay == 0 {
		return 0
	}
	entered := queueStart(run)
	if entered.IsZero() {
		return 0
	}
	return min(delay, max(0, entered.Add(delay).Sub(now)))
}

// Page the queue before filtering it for a particular runner. Recovery has its own
// bound so an upgrade can resume even behind a full ordinary scan.
func claimPage(ctx context.Context, db *sql.DB, now time.Time, after object, recoverFor string) ([]object, error) {
	args := []any{database.UTCDateTime(timestamp(now))}
	filter := `status='queued' AND (available_at IS NULL OR available_at<=?)`
	order := `priority,created_at,id`
	outer := `r.priority,r.created_at,r.id`
	if recoverFor != "" {
		filter += ` AND failure_reason='runnerUpgrade' AND queue_entered_at>? AND execution_history->-1->>'runnerId'=?`
		args = append(args, database.UTCDateTime(timestamp(now.Add(-5*time.Minute))), recoverFor)
		order = `queue_entered_at,id`
		outer = `r.queue_entered_at,r.id`
	} else if after != nil {
		filter += ` AND (priority,created_at,id)>(?,?::timestamp,?)`
		args = append(args, after["priority"], after["cursor_time"], after["id"])
	}
	args = append(args, claimPageSize)
	return query(ctx, db, `SELECT r.*,a.name,a.tool,a.model,a.model_entries,a.runner_ids,a.status AS agent_status,a.archived_at,a.deleted_at,
 c.runner_id AS conversation_runner,c.project_id,
 COALESCE(r.last_runner,
 (SELECT b.runner_id FROM ag_runs b WHERE b.subject_kind=r.subject_kind AND b.subject_id=r.subject_id AND b.runner_id IS NOT NULL AND b.status IN ('dispatched','running') ORDER BY b.updated_at DESC LIMIT 1),
 (SELECT s.runner_id FROM ag_sessions s WHERE s.subject_kind=r.subject_kind AND s.subject_id=r.subject_id ORDER BY s.updated_at DESC LIMIT 1)) AS preferred_runner,
 (SELECT COUNT(*) FROM ag_runs b WHERE b.agent_id=r.agent_id AND b.status IN ('dispatched','running'))>=GREATEST(1,a.max_concurrent_runs) AS at_limit,
 EXISTS(SELECT 1 FROM ag_runs b WHERE b.subject_kind=r.subject_kind AND b.subject_id=r.subject_id AND b.thread_scope=r.thread_scope AND b.status IN ('dispatched','running')) AS busy
 FROM (SELECT id,agent_id,agent_type,priority,created_at,created_at::text AS cursor_time,queue_entered_at,available_at,subject_id,subject_kind,thread_scope,actor_user_id,runner_pin_id,runner_preference,team_only_variables,comment_root_run_id,fresh_session,requires,
 execution_history->-1->>'runnerId' AS last_runner,
 CASE WHEN runner_pin_id IS NOT NULL AND NOT fresh_session THEN tool END AS pinned_tool,
 CASE WHEN runner_pin_id IS NOT NULL AND NOT fresh_session THEN model END AS pinned_model,
 CASE WHEN runner_pin_id IS NOT NULL AND NOT fresh_session THEN execution_history->-1 END AS previous
 FROM ag_runs WHERE `+filter+` ORDER BY `+order+` LIMIT ?) r LEFT JOIN ag_agents a ON a.id=r.agent_id
 LEFT JOIN ag_conversations c ON r.subject_kind='conversation' AND c.id=r.subject_id AND c.user_id=r.actor_user_id ORDER BY `+outer, args...)
}

func (s *claimScan) poll(ctx context.Context, h *host.Host, runnerID string, request claimRequest) (object, error) {
	s.full = false
	if !database.IsPostgres(h.DB) {
		return s.locked(ctx, h, runnerID, request, nil, nil)
	}
	empty := object{"runs": []object{}}
	if *request.Free == 0 {
		return empty, nil
	}
	runner, err := lookup(ctx, h.DB, `"ag_runners"`, runnerID, "Runner")
	if err != nil {
		return nil, err
	}
	if runner["status"] != "online" || runnerLowOnDisk(runner) {
		return empty, nil
	}
	if truth(runner["accept_jobs"]) {
		var jobs bool
		if err := h.DB.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM ag_jobs WHERE status='queued' AND executor='build' AND (available_at IS NULL OR available_at<=?))`, database.UTCDateTime(instant())).Scan(&jobs); err != nil {
			return nil, err
		}
		if jobs {
			result, err := s.locked(ctx, h, runnerID, request, nil, nil)
			if err != nil || s.full || result["jobs"] != nil {
				return result, err
			}
		}
	}
	if runnerDraining(runner) || s.pages >= claimPageLimit {
		return empty, nil
	}
	free, used, err := runnerCapacity(ctx, h.DB, runner)
	if err != nil || free <= 0 {
		return empty, err
	}
	now := time.Now().UTC()
	seen := make(map[string]bool)
	var after object
	for s.pages < claimPageLimit {
		s.pages++
		page, err := claimPage(ctx, h.DB, now, after, "")
		if err != nil || len(page) == 0 {
			return empty, err
		}
		ordinary := len(page)
		last := page[ordinary-1]
		recovery := 0
		if after == nil {
			resumptions, err := claimPage(ctx, h.DB, now, nil, runnerID)
			if err != nil {
				return nil, err
			}
			recovery = len(resumptions)
			if recovery != 0 {
				page = append(resumptions, page...)
			}
		}
		after = last
		peers, err := placementPeers(ctx, h.DB, page, runnerID, now)
		if err != nil {
			return nil, err
		}
		for index, run := range page {
			id := text(run["id"])
			if seen[id] {
				continue
			}
			seen[id] = true
			if run["agent_type"] == "online" || run["agent_status"] != "enabled" || run["archived_at"] != nil || run["deleted_at"] != nil || truth(run["at_limit"]) || truth(run["busy"]) {
				continue
			}
			pin := first(text(run["runner_pin_id"]), text(run["conversation_runner"]))
			if pin != "" && pin != runnerID {
				continue
			}
			if runner["trust"] != "team" && runner["owner_user_id"] != run["actor_user_id"] && subjectBinding(h, text(run["subject_kind"])).ActsAs == nil {
				continue
			}
			agent := object{"id": run["agent_id"], "name": run["name"], "tool": run["tool"], "model": run["model"], "model_entries": run["model_entries"], "runner_ids": run["runner_ids"]}
			if !runnerAllowsAgent(runner, agent) || !covers(runner, strs(run["requires"])) {
				continue
			}
			run["tool"], run["model"] = run["pinned_tool"], run["pinned_model"]
			if previous := obj(run["previous"]); previous != nil {
				run["tool"], run["model"] = previous["tool"], previous["model"]
			}
			entry := chooseTool(runner, agent, run, request.Tools, used, now)
			if entry == nil {
				continue
			}
			preferred := text(run["preferred_runner"])
			bound := index < recovery || pin != "" || preferred == runnerID
			if !bound && peers[preferred] != nil {
				deferToPeer, err := readyPeer(ctx, h, peers[preferred], run, agent, now)
				if err != nil {
					return nil, err
				}
				if deferToPeer {
					continue
				}
			}
			tool := text(entry["kind"])
			if wait := claimPace(runner, run, tool, used[tool], time.Now(), bound); wait > 0 {
				timer := time.NewTimer(wait)
				select {
				case <-ctx.Done():
					timer.Stop()
					return empty, nil
				case <-timer.C:
				}
			}
			if ctx.Err() != nil {
				return empty, nil
			}
			out, err := s.claimCandidate(ctx, h, runner, run, request)
			if err != nil || s.full || len(out["runs"].([]object)) > 0 {
				return out, err
			}
		}
		if ordinary < claimPageSize {
			break
		}
	}
	return empty, nil
}
