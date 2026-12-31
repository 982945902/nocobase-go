package verification

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"math/big"
	"net/http"
	"time"

	"nocobase.local/server/internal/caching"
	"nocobase.local/server/internal/collection"
	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/repoinput"
	"nocobase.local/server/internal/secrets"
)

const codePurpose = "nocobase/verification/code"

type SMSDelivery interface {
	SMSChannels(context.Context) (map[string]map[string]any, error)
	SendTransientForType(context.Context, string, string, map[string]any) (bool, error)
}

type Binding struct {
	access   Access
	keys     map[int]string
	versions []int
	counter  caching.Counter
	delivery SMSDelivery
	logger   *slog.Logger
}

func NewBinding(access Access, keys []config.SecretKey, cache *caching.Service, delivery SMSDelivery, logger *slog.Logger) (*Binding, error) {
	counter, err := cache.GetCounter("verification-send", "")
	if err != nil {
		return nil, err
	}
	b := &Binding{access: access, keys: make(map[int]string, len(keys)), versions: make([]int, 0, len(keys)), counter: counter, delivery: delivery, logger: logger}
	for _, key := range keys {
		if _, ok := b.keys[key.Version]; ok {
			return nil, errors.New("duplicate verification key version")
		}
		value, err := secrets.DeriveValue(key, codePurpose)
		if err != nil {
			return nil, err
		}
		b.keys[key.Version] = value
		b.versions = append(b.versions, key.Version)
	}
	return b, nil
}

type Invocation struct {
	*Binding
	UserID  string
	request *http.Request
}

func (b *Binding) Open(r *http.Request, optional bool) (*Invocation, error) {
	id, err := b.access.user(r, optional)
	if err != nil {
		return nil, err
	}
	return &Invocation{Binding: b, UserID: id, request: r}, nil
}

func (v *Invocation) Call(ctx context.Context, catalog *collection.Catalog, method string, input json.RawMessage) (json.RawMessage, error) {
	value, err := v.dispatch(ctx, catalog, method, input)
	if err != nil {
		return nil, errors.New("verification host operation failed")
	}
	return json.Marshal(value)
}

func (v *Invocation) dispatch(ctx context.Context, catalog *collection.Catalog, method string, input json.RawMessage) (any, error) {
	switch method {
	case "verification.session":
		return map[string]any{"userId": v.UserID, "scoped": v.request.Header.Get("X-API-Key") != ""}, nil
	case "verification.address":
		return v.access.ClientAddress(v.request), nil
	case "verification.versions":
		return v.versions, nil
	case "verification.code":
		return rand.Int(rand.Reader, big.NewInt(1000000))
	case "verification.token":
		var token [32]byte
		if _, err := rand.Read(token[:]); err != nil {
			return nil, err
		}
		return base64.RawURLEncoding.EncodeToString(token[:]), nil
	case "verification.digest":
		var in struct {
			Data    string
			Version *int
		}
		if err := json.Unmarshal(input, &in); err != nil {
			return nil, err
		}
		if in.Version == nil {
			return digest([]byte(in.Data)), nil
		}
		key, ok := v.keys[*in.Version]
		if !ok {
			return nil, errors.New("unknown verification key")
		}
		mac := hmac.New(sha256.New, []byte(key))
		mac.Write([]byte(in.Data))
		return hex.EncodeToString(mac.Sum(nil)), nil
	case "verification.equal":
		var in struct{ Left, Right []byte }
		if err := json.Unmarshal(input, &in); err != nil {
			return nil, err
		}
		return hmac.Equal(in.Left, in.Right), nil
	case "verification.increment":
		var in struct {
			Key string
			TTL int64
		}
		if err := json.Unmarshal(input, &in); err != nil {
			return nil, err
		}
		if len(in.Key) != 64 || in.TTL <= 0 || in.TTL > 3600000 {
			return nil, errors.New("invalid sender quota window")
		}
		n, err := v.counter.Increment(ctx, in.Key, 1, time.Duration(in.TTL)*time.Millisecond)
		return n.Count, err
	case "verification.channels":
		return v.delivery.SMSChannels(ctx)
	case "verification.send":
		var in struct {
			Channel string
			Message map[string]any
		}
		if err := json.Unmarshal(input, &in); err != nil {
			return nil, err
		}
		return v.delivery.SendTransientForType(ctx, in.Channel, "sms", in.Message)
	case "verification.audit":
		var event struct{ Event, Scene, UserID string }
		if err := json.Unmarshal(input, &event); err != nil {
			return nil, err
		}
		v.logger.InfoContext(ctx, "Verification event.", "event", event.Event, "scene", event.Scene, "userId", event.UserID)
		return nil, nil
	case "verification.repository":
		return v.repository(ctx, catalog, input)
	}
	return nil, errors.New("unsupported verification host operation")
}

func (v *Invocation) repository(ctx context.Context, catalog *collection.Catalog, input json.RawMessage) (any, error) {
	var in struct {
		Table          string
		Action         repoinput.Action
		Filter, Values repoinput.Object
		IfVersion      *int
	}
	if err := json.Unmarshal(input, &in); err != nil {
		return nil, err
	}
	var columns []string
	pk := "id"
	switch in.Table {
	case "userPhones":
		pk = "userId"
		columns = []string{"userId", "phone", "bindingId", "verifiedAt", "version"}
	case "verificationCodes":
		columns = []string{"id", "challengeId", "sentAt", "codeHash", "keyVersion", "attempts", "expiresAt", "version"}
	case "verificationStepUpTokens":
		columns = []string{"id", "userId", "bindingId", "tokenHash", "expiresAt", "version"}
	case "verificationNumberLimits":
		columns = []string{"id", "sentAt", "windowStartedAt", "windowCount", "version"}
	default:
		return nil, errors.New("verification collection required")
	}
	target, ok := catalog.Lookup(in.Table)
	if !ok || target.OptimisticLock != "version" {
		return nil, errors.New("versioned verification collection required")
	}
	fields := *target.Input()
	fields.Fields = make(map[string]repoinput.Field, len(columns))
	for _, name := range columns {
		fields.Fields[name] = target.Input().Fields[name]
	}
	options := repoinput.Object{}
	if in.Action != repoinput.CreateOne {
		id, ok := in.Filter[pk].(string)
		if !ok || id == "" || len(in.Filter) != 1 {
			return nil, errors.New("verification identity required")
		}
		if pk == "userId" && id != v.UserID {
			return nil, errors.New("invalid phone owner")
		}
		options["filter"] = in.Filter
	}
	switch in.Action {
	case repoinput.FindOne:
		options["select"] = repoinput.Object{"kind": "select", "version": 1, "root": repoinput.Object{"kind": "selection", "fields": columns}}
	case repoinput.UpdateOne:
		if in.IfVersion == nil || *in.IfVersion < 1 || in.Values[pk] != nil {
			return nil, errors.New("verification version required")
		}
		options["ifVersion"] = *in.IfVersion
		options["values"] = in.Values
	case repoinput.CreateOne:
		if pk == "userId" && (v.UserID == "" || in.Values[pk] != v.UserID) {
			return nil, errors.New("invalid phone owner")
		}
		options["values"] = in.Values
	default:
		return nil, errors.New("invalid verification operation")
	}
	req, err := repoinput.Normalize(in.Action, options, &fields, nil)
	if err != nil {
		return nil, err
	}
	result, err := target.Execute(ctx, req)
	if err != nil {
		var state interface{ SQLState() string }
		var problem *repoinput.RepositoryError
		if errors.As(err, &state) && state.SQLState() == "23505" {
			return map[string]string{"conflict": "23505"}, nil
		}
		if errors.As(err, &problem) && (problem.Code == "VERSION_CONFLICT" || problem.Code == "RECORD_NOT_FOUND") {
			return map[string]string{"conflict": problem.Code}, nil
		}
		return nil, err
	}
	if in.Action != repoinput.FindOne {
		return nil, nil
	}
	return result, nil
}
