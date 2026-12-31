package demomode

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"time"

	"github.com/google/uuid"
	"golang.org/x/text/language"

	"nocobase.local/server/internal/config"
)

type dailySchedule struct {
	Enabled  bool   `json:"enabled"`
	Hour     int    `json:"hour"`
	Minute   int    `json:"minute"`
	Timezone string `json:"timezone"`
	Language string `json:"language"`
	location *time.Location
}

func scheduleSettings(cfg config.Config) (dailySchedule, error) {
	v := dailySchedule{Enabled: true, Hour: 3, Timezone: "UTC", Language: "en-US"}
	for _, item := range []struct {
		name string
		max  int
		out  *int
	}{{"hour", 23, &v.Hour}, {"minute", 59, &v.Minute}} {
		if value := cfg.Setting("demoMode.dailyReset." + item.name).Value; value != nil {
			number, err := strconv.Atoi(fmt.Sprint(value))
			if err != nil || number < 0 || number > item.max {
				return v, fmt.Errorf("demoMode.dailyReset.%s must be an integer from 0 to %d", item.name, item.max)
			}
			*item.out = number
		}
	}
	for _, item := range []struct {
		name string
		max  int
		out  *string
	}{{"timezone", 128, &v.Timezone}, {"language", 16, &v.Language}} {
		if value := cfg.Setting("demoMode.dailyReset." + item.name).Value; value != nil {
			text, ok := value.(string)
			if !ok || len(text) == 0 || len(text) > item.max {
				return v, fmt.Errorf("invalid demoMode.dailyReset.%s", item.name)
			}
			*item.out = text
		}
	}
	location, err := time.LoadLocation(v.Timezone)
	if err != nil || v.Timezone == "Local" {
		return v, fmt.Errorf("demoMode.dailyReset.timezone must be a valid IANA time zone")
	}
	if _, err := language.Parse(v.Language); err != nil {
		return v, fmt.Errorf("demoMode.dailyReset.language must be a valid dataset language tag")
	}
	v.location = location
	return v, nil
}

func (d dailySchedule) matches(instant time.Time, lastDay string) bool {
	local := instant.In(d.location)
	day := local.Format(time.DateOnly)
	if day == lastDay || local.Hour() != d.Hour || local.Minute() != d.Minute {
		return false
	}
	_, offset := local.Zone()
	older := instant.Add(-3 * time.Hour).In(d.location)
	_, oldOffset := older.Zone()
	if oldOffset > offset {
		candidate := instant.Add(time.Duration(offset-oldOffset) * time.Second).In(d.location)
		if candidate.Format(time.DateOnly) == day && candidate.Hour() == d.Hour && candidate.Minute() == d.Minute {
			return false
		}
	}
	return true
}

func (d dailySchedule) nextRun(now time.Time, lastDay string) any {
	if d.location == nil {
		return nil
	}
	first := now.UTC().Truncate(time.Minute).Add(time.Minute)
	for i := range 3 * 24 * 60 {
		candidate := first.Add(time.Duration(i) * time.Minute)
		if d.matches(candidate, lastDay) {
			return candidate.Format("2006-01-02T15:04:05.000Z")
		}
	}
	return nil
}

func (s *Service) runSchedule(ctx context.Context) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		if err := s.runDaily(ctx, time.Now()); err != nil && ctx.Err() == nil {
			slog.Warn("Demo daily reset could not run", "dataset", s.dataset.ID)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (s *Service) runDaily(ctx context.Context, now time.Time) error {
	if ctx.Err() != nil || s.schedule.location == nil {
		return ctx.Err()
	}
	r, err := s.getDataset(ctx)
	if err != nil || !r.actor.Valid || r.active() && !r.stale(now) {
		return err
	}
	// An earlier retry can be due even after local midnight.
	var pending struct {
		day, token, state   string
		attempt             int
		start, update, next any
	}
	err = s.db.QueryRowContext(ctx, s.firstRow(`SELECT "day","token","state","attempt","started_at","updated_at","next_at" FROM "demo_mode_daily_resets" WHERE "state" IN ('running','retry') ORDER BY "day"`)).Scan(
		&pending.day, &pending.token, &pending.state, &pending.attempt, &pending.start, &pending.update, &pending.next,
	)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if pending.state == "running" && now.Sub(instant(pending.update)) < operationStale {
		return nil
	}
	if pending.state == "retry" && now.Before(instant(pending.next)) {
		return nil
	}
	if pending.state == "running" && r.state == "ready" && r.operation.String == "reset" && !instant(r.finished).Before(instant(pending.start)) {
		return s.finishDaily(ctx, pending.day, pending.token, pending.attempt, nil)
	}
	day, attempt := pending.day, pending.attempt+1
	token := uuid.NewString()
	stamp := s.datasetTimestamp(now)
	var result sql.Result
	if day == "" {
		local := now.In(s.schedule.location)
		day = local.Format(time.DateOnly)
		var lastDay sql.NullString
		if err := s.db.QueryRowContext(ctx, `SELECT "last_day" FROM "demo_mode_configuration" WHERE "id"='default'`).Scan(&lastDay); err != nil {
			return err
		}
		admitted := false
		for i := range 16 {
			candidate := now.Add(-time.Duration(i) * time.Minute)
			if candidate.In(s.schedule.location).Format(time.DateOnly) == day && s.schedule.matches(candidate, lastDay.String) {
				admitted = true
				break
			}
		}
		if !admitted {
			return nil
		}
		result, err = s.db.ExecContext(ctx, s.insertIfMissing(`INSERT INTO "demo_mode_daily_resets"("day","token","state","attempt","started_at","updated_at") VALUES (?,?,'running',1,?,?)`, "day", "day"), day, token, stamp, stamp)
	} else if attempt > 3 {
		return s.finishDaily(ctx, day, pending.token, pending.attempt, fmt.Errorf("demo reset retry limit reached"))
	} else {
		result, err = s.db.ExecContext(ctx, `UPDATE "demo_mode_daily_resets" SET "token"=?,"state"='running',"attempt"=?,"started_at"=?,"updated_at"=?,"next_at"=NULL WHERE "day"=? AND "token"=?`, token, attempt, stamp, stamp, day, pending.token)
	}
	if err != nil {
		return err
	}
	claimed, err := result.RowsAffected()
	if err != nil || claimed != 1 {
		return err
	}
	operationErr := s.RunDataset(ctx, "reset", r.actor.String, s.schedule.Language)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return s.finishDaily(ctx, day, token, attempt, operationErr)
}

func (s *Service) finishDaily(ctx context.Context, day, token string, attempt int, operationErr error) error {
	now := time.Now()
	state := "done"
	var next, failure any
	if operationErr != nil {
		state, failure = "failed", `{"message":"The scheduled demo reset failed."}`
		if attempt < 3 {
			state, next = "retry", s.datasetTimestamp(now.Add(time.Duration(attempt)*time.Minute))
		}
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, `UPDATE "demo_mode_daily_resets" SET "state"=?,"updated_at"=?,"next_at"=?,"failure"=? WHERE "day"=? AND "token"=?`, state, s.datasetTimestamp(now), next, failure, day, token)
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err != nil || count != 1 {
		return err
	}
	if operationErr == nil {
		if _, err := tx.ExecContext(ctx, `UPDATE "demo_mode_configuration" SET "last_day"=? WHERE "id"='default' AND ("last_day" IS NULL OR "last_day"<?)`, day, day); err != nil {
			return err
		}
	}
	return tx.Commit()
}
