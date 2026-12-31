package idgenerator

import (
	"errors"
	"fmt"
	"math"
	"strconv"
	"sync"
	"time"

	"nocobase.local/server/internal/config"
)

const (
	epochSeconds   = 1_605_024_000
	maxWorkerID    = 31
	maxSequence    = 65_535
	sequenceCount  = maxSequence + 1
	idsPerSecond   = (maxWorkerID + 1) * sequenceCount
	maxSafeInteger = 1<<53 - 1
)

var (
	errWorkerInteger = errors.New("Snowflake workerId must be an integer between 0 and 31.")
	errInvalidEpoch  = errors.New("Snowflake epoch must be a non-negative Unix timestamp.")
	errInvalidClock  = errors.New("Snowflake clock must return a non-negative Unix timestamp in milliseconds.")
	errClockEpoch    = errors.New("Snowflake clock is earlier than the configured epoch.")
	errSequence      = errors.New("Snowflake sequence exhausted for the current second.")
	errUnsafeID      = errors.New("Snowflake ID exceeds the JavaScript safe integer range.")
)

// Generator produces NocoBase IDs and can be shared by concurrent callers.
// Each worker ID must belong to a single generator among cooperating processes.
type Generator struct {
	workerID int64
	epoch    float64
	clock    func() float64

	mu            sync.Mutex
	lastTimestamp float64
	sequence      int64
	storage       string
	reservedUntil int64
}

// New constructs a generator using the deployment's Snowflake settings.
func New(cfg config.Config) (*Generator, error) {
	setting := cfg.Setting("snowflake").Value
	section, ok := setting.(map[string]any)
	if setting == nil && cfg.ConfigFile == "" {
		section = map[string]any{"workerId": 0}
	} else if !ok {
		return nil, errWorkerInteger
	}
	g, err := newGenerator(section["workerId"], section["epoch"], systemClock)
	if err != nil {
		return nil, err
	}
	g.storage = cfg.Paths.Storage
	return g, nil
}

func systemClock() float64 { return float64(time.Now().UnixMilli()) }

func newGenerator(workerValue, epochValue any, clock func() float64) (*Generator, error) {
	worker, ok := numericValue(workerValue)
	if !ok || !safeInteger(worker) {
		return nil, errWorkerInteger
	}
	if worker < 0 || worker > maxWorkerID {
		return nil, fmt.Errorf("Snowflake workerId must be between 0 and %d.", maxWorkerID)
	}

	epoch := float64(epochSeconds)
	if epochValue != nil {
		epoch, ok = numericValue(epochValue)
		if !ok || !finiteNonnegative(epoch) {
			return nil, errInvalidEpoch
		}
		if epoch > 1e12 {
			epoch /= 1_000
		}
		epoch = math.Floor(epoch)
	}

	return &Generator{workerID: int64(worker), epoch: epoch, clock: clock, lastTimestamp: -1}, nil
}

// Generate returns the next JavaScript-safe integer ID.
func (g *Generator) Generate() (int64, error) {
	g.mu.Lock()
	defer g.mu.Unlock()

	now := g.clock()
	if !finiteNonnegative(now) {
		return 0, errInvalidClock
	}
	timestamp := math.Floor(now / 1_000)
	if timestamp < g.lastTimestamp {
		return 0, fmt.Errorf("Snowflake clock moved backwards by %.0f second(s).", g.lastTimestamp-timestamp)
	}
	var sequence int64
	if timestamp == g.lastTimestamp {
		if g.sequence == maxSequence {
			return 0, errSequence
		}
		sequence = g.sequence + 1
	} else if g.storage == "" {
		// The upstream in-memory generator resets before validating an advance.
		g.sequence = 0
	}

	offset := timestamp - g.epoch
	if offset < 0 {
		return 0, errClockEpoch
	}
	if offset > maxSafeInteger/idsPerSecond {
		return 0, errUnsafeID
	}

	base := int64(offset)*idsPerSecond + g.workerID*sequenceCount
	if g.storage != "" && (timestamp != g.lastTimestamp || sequence > g.reservedUntil) {
		first, last, err := g.reserve(base)
		if err != nil {
			return 0, err
		}
		sequence, g.reservedUntil = first, last
	}
	g.lastTimestamp, g.sequence = timestamp, sequence
	return base + sequence, nil
}

// GenerateString consumes the next ID and formats it as decimal digits.
func (g *Generator) GenerateString() (string, error) {
	id, err := g.Generate()
	if err != nil {
		return "", err
	}
	return strconv.FormatInt(id, 10), nil
}

func finiteNonnegative(number float64) bool {
	return number >= 0 && !math.IsInf(number, 1)
}

func safeInteger(number float64) bool {
	return math.Abs(number) <= maxSafeInteger && math.Trunc(number) == number
}

func numericValue(value any) (float64, bool) {
	switch number := value.(type) {
	case int:
		return float64(number), true
	case int64:
		return float64(number), true
	case uint64:
		return float64(number), true
	case float64:
		return number, true
	default:
		return 0, false
	}
}
