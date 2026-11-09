package energy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"github.com/redis/go-redis/v9"
)

func load(path string, now time.Time) (Totals, error) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return Totals{Version: 1, Since: now.UTC()}, nil
	}
	if err != nil {
		return Totals{}, err
	}
	var t Totals
	if err = json.Unmarshal(raw, &t); err != nil {
		return t, err
	}
	return t, t.validate()
}

func save(path string, t Totals) error {
	if err := t.validate(); err != nil {
		return err
	}
	raw, err := json.Marshal(t)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".energy-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	defer f.Close()
	if _, err = f.Write(append(raw, '\n')); err != nil {
		return err
	}
	if err = f.Sync(); err != nil {
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	if err = os.Rename(f.Name(), path); err != nil {
		return err
	}
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}

func snapshot(ctx context.Context, client *redis.Client) (map[string]string, [2]map[string]string, error) {
	pipe := client.TxPipeline()
	vehicle := pipe.HGetAll(ctx, "vehicle")
	b0 := pipe.HGetAll(ctx, "battery:0")
	b1 := pipe.HGetAll(ctx, "battery:1")
	_, err := pipe.Exec(ctx)
	return vehicle.Val(), [2]map[string]string{b0.Val(), b1.Val()}, err
}

func publish(ctx context.Context, client *redis.Client, fields map[string]any) error {
	pipe := client.TxPipeline()
	pipe.HSet(ctx, "energy", fields)
	pipe.Publish(ctx, "energy", "updated-at")
	_, err := pipe.Exec(ctx)
	return err
}

// heartbeatInterval is how often the snapshot is re-read and re-published
// without any change notification. The dashboard treats a snapshot whose
// updated-at is older than ten seconds as unavailable, so this has to stay
// well below that.
var heartbeatInterval = 5 * time.Second

// coalesceDelay gathers the burst of notifications one battery read produces.
const coalesceDelay = 300 * time.Millisecond

// comparable drops updated-at, which changes on every publish, so that a
// snapshot is only written early when something else in it changed.
func comparable(fields map[string]any) map[string]string {
	out := make(map[string]string, len(fields))
	for k, v := range fields {
		if k != "updated-at" {
			out[k] = fmt.Sprint(v)
		}
	}
	return out
}

func sameFields(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if w, ok := b[k]; !ok || w != v {
			return false
		}
	}
	return true
}

// Run never commands batteries or changes their sampling/activation policy.
// The durable file is authoritative; Redis is only the presentation snapshot.
//
// It reads the vehicle and battery hashes when one of them announces a change
// and otherwise every heartbeatInterval. Battery samples arrive about every 40
// seconds and the totals only move with them, so a once-a-second read and
// publish was almost entirely repeated work.
func Run(ctx context.Context, client *redis.Client, path string, logger *slog.Logger) error {
	now := time.Now()
	totals, err := load(path, now)
	if err != nil {
		return fmt.Errorf("load energy accounting: %w", err)
	}
	if totals.Intervals > 0 {
		totals.Gaps++ // Baselines cannot account for process downtime.
	}
	if err = save(path, totals); err != nil {
		return fmt.Errorf("save energy accounting: %w", err)
	}
	a := New(totals, now)
	saved := totals

	sub := client.Subscribe(ctx, "vehicle", "battery:0", "battery:1")
	defer sub.Close()
	notifications := sub.Channel()

	ticker := time.NewTicker(heartbeatInterval)
	defer ticker.Stop()
	var lastPublished map[string]string
	heartbeat := true // the first pass publishes unconditionally
	for {
		readCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		vehicle, packs, readErr := snapshot(readCtx, client)
		cancel()
		if ctx.Err() != nil {
			return nil
		}
		status := "collecting"
		if readErr != nil {
			a.Break()
			status = "unavailable"
			logger.Warn("energy snapshot unavailable", "error", readErr)
		} else {
			status = a.Observe(time.Now(), vehicle, packs)
		}
		if a.Totals != saved {
			if err = save(path, a.Totals); err != nil {
				// Retain the unsaved baseline in memory to retry without counting twice,
				// but never publish totals that a restart would immediately roll back.
				logger.Error("save energy accounting", "error", err)
				status = "storage-error"
			} else {
				saved = a.Totals
			}
		}
		presentation := *a
		presentation.Totals = saved
		fields := presentation.Fields(time.Now(), status)
		current := comparable(fields)
		if heartbeat || lastPublished == nil || !sameFields(current, lastPublished) {
			pubCtx, pubCancel := context.WithTimeout(ctx, 2*time.Second)
			err = publish(pubCtx, client, fields)
			pubCancel()
			if err != nil {
				if ctx.Err() == nil {
					logger.Warn("publish energy accounting", "error", err)
				}
			} else {
				lastPublished = current
			}
		}
		heartbeat = false
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			heartbeat = true
		case _, ok := <-notifications:
			if !ok {
				notifications = nil // the heartbeat still keeps the snapshot current
				continue
			}
			// One battery read touches many fields: let the burst finish.
			timer := time.NewTimer(coalesceDelay)
		drain:
			for {
				select {
				case <-ctx.Done():
					timer.Stop()
					return nil
				case _, open := <-notifications:
					if !open {
						notifications = nil
					}
				case <-timer.C:
					break drain
				}
			}
		}
	}
}
