package apikeys

import (
	"context"
	"encoding/json"
)

func (s *Service) systemOperation(ctx context.Context, who *actor, op, id string, in json.RawMessage) (any, error) {
	switch op {
	case "list":
		input := systemListInput{Page: 1, PageSize: 50}
		if len(in) != 0 {
			if err := decodeSystemInput(in, &input); err != nil {
				return nil, err
			}
		}
		if input.Page < 1 || input.PageSize < 1 || input.PageSize > 100 {
			return nil, bad("VALIDATION_FAILED", "Invalid pagination.")
		}
		data, total, err := s.listSystemKeys(ctx, input)
		if err != nil {
			return nil, err
		}
		return map[string]any{"data": data, "total": total}, nil
	case "get":
		return s.getSystemKey(ctx, id)
	case "events":
		data, err := s.systemEvents(ctx, id)
		if err != nil {
			return nil, err
		}
		return data, nil
	case "create":
		var input createInput
		if err := decodeSystemInput(in, &input); err != nil {
			return nil, err
		}
		input, scope, days, err := parseCreate(input, true)
		if err != nil {
			return nil, err
		}
		return s.createSystemKey(ctx, who, input, scope, days)
	case "update":
		var input systemUpdate
		if err := decodeSystemInput(in, &input); err != nil {
			return nil, err
		}
		return s.changeSystemKey(ctx, who, id, "update", input, nil)
	case "setPermissions":
		var input systemPermissionsInput
		if err := decodeSystemInput(in, &input); err != nil {
			return nil, err
		}
		return s.changeSystemKey(ctx, who, id, "permissions", systemUpdate{}, input.Permissions)
	case "remove":
		return s.changeSystemKey(ctx, who, id, "delete", systemUpdate{}, nil)
	case "rotate", "enable", "disable":
		return s.changeSystemKey(ctx, who, id, op, systemUpdate{}, nil)
	default:
		return nil, noSystemKey()
	}
}

func decodeSystemInput(in json.RawMessage, dest any) error {
	if err := json.Unmarshal(in, dest); err != nil {
		return bad("VALIDATION_FAILED", "Invalid JSON request body.")
	}
	return nil
}
