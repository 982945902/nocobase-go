package installer

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"time"

	"nocobase.local/server/internal/migration"
)

type ChecksumRepair struct {
	Token      string             `json:"token"`
	Connection string             `json:"connection"`
	Changes    []migration.Change `json:"changes"`
}

func previewRelease(ctx context.Context, l layout, id string, env map[string]string) (migration.Preview, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	root := l.release(id)
	out, err := execute(ctx, root, processEnv(env), nil, filepath.Join(root, binary), "--root", root, "--upgrade-preview")
	if err != nil {
		return migration.Preview{}, fail("UPGRADE_PREVIEW_FAILED", 2, err)
	}
	var plan migration.Preview
	if err = json.Unmarshal(out, &plan); err != nil || plan.Pending < 0 || plan.AutomaticRepairs < 0 || plan.Connection == "" || plan.Changes == nil {
		return plan, failure("UPGRADE_PREVIEW_FAILED", 2, "target release returned an invalid upgrade plan")
	}
	for _, c := range plan.Changes {
		if (c.Kind != "migration" && c.Kind != "seed") || c.Package == "" || c.Name == "" || c.SourceChecksum == "" || c.RecordedChecksum == c.SourceChecksum {
			return plan, failure("UPGRADE_PREVIEW_FAILED", 2, "target release returned an invalid checksum change")
		}
	}
	return plan, nil
}
func repairRelease(ctx context.Context, l layout, id string, env map[string]string, plan migration.Preview) error {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	data, err := json.Marshal(plan)
	if err != nil {
		return err
	}
	root := l.release(id)
	_, err = execute(ctx, root, processEnv(env), bytes.NewReader(data), filepath.Join(root, binary), "--root", root, "--upgrade-repair")
	return err
}
func checkApproval(l layout, s State, r Release, plan migration.Preview, approval string) error {
	if len(plan.Changes) == 0 {
		if approval != "" {
			return failure("CHECKSUM_REPAIR_STALE", 2, "the approved checksum changes are no longer pending")
		}
		return nil
	}
	payload, err := json.Marshal([]any{l.root, s.AppName, s.Current, r.Version, plan.Connection, plan.Changes})
	if err != nil {
		return err
	}
	digest := sha256.Sum256(payload)
	token := hex.EncodeToString(digest[:])
	if approval == token {
		return nil
	}
	details := struct {
		ChecksumRepair ChecksumRepair `json:"checksumRepair"`
	}{ChecksumRepair: ChecksumRepair{Token: token, Connection: plan.Connection, Changes: plan.Changes}}
	return &Error{Code: "CHECKSUM_REPAIR_REQUIRED", Exit: 2, Details: details, Message: fmt.Sprintf("review %d checksum changes and pass --repair-checksums %s to approve this exact plan", len(plan.Changes), token)}
}
func sameRepairPlan(a, b migration.Preview) bool {
	return a.Connection == b.Connection && a.AutomaticRepairs == b.AutomaticRepairs && slices.Equal(a.Changes, b.Changes)
}
