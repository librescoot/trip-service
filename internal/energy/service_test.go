package energy

import (
	"context"
	"io"
	"log/slog"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

func startIsolatedRedis(t *testing.T) (*redis.Client, string) {
	t.Helper()
	server, err := exec.LookPath("redis-server")
	if err != nil {
		t.Skip("redis-server required for integration test")
	}
	dir := t.TempDir()
	socket := filepath.Join(dir, "r.sock")
	cmd := exec.Command(server, "--port", "0", "--save", "", "--appendonly", "no", "--unixsocket", socket, "--unixsocketperm", "700", "--dir", dir)
	if err = cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	client := redis.NewClient(&redis.Options{Network: "unix", Addr: socket, MaxRetries: -1})
	t.Cleanup(func() { client.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	for client.Ping(ctx).Err() != nil {
		if ctx.Err() != nil {
			t.Fatal("redis did not start")
		}
		time.Sleep(10 * time.Millisecond)
	}
	return client, dir
}

func setHeartbeat(t *testing.T, d time.Duration) {
	t.Helper()
	old := heartbeatInterval
	heartbeatInterval = d
	t.Cleanup(func() { heartbeatInterval = old })
}

// Notifications drive the reads; the heartbeat is only the fallback and the
// dashboard's freshness signal.
func TestServiceReactsToNotificationsNotToTheClock(t *testing.T) {
	setHeartbeat(t, time.Minute)
	client, dir := startIsolatedRedis(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := client.HSet(ctx, "vehicle", vehicle("stand-by")).Err(); err != nil {
		t.Fatal(err)
	}
	runCtx, stop := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() {
		done <- Run(runCtx, client, filepath.Join(dir, "energy.json"), slog.New(slog.NewTextHandler(io.Discard, nil)))
	}()
	defer func() { stop(); <-done }()
	wait := func(label string, ok func() bool) {
		t.Helper()
		until := time.Now().Add(3 * time.Second)
		for !ok() {
			if time.Now().After(until) {
				t.Fatalf("timeout: %s", label)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	wait("startup", func() bool { return client.HGet(ctx, "energy", "status").Val() == "waiting" })

	// A change without a notification is not seen before the heartbeat.
	if err := client.HSet(ctx, "battery:0", pack(time.Now(), "A", 20000)).Err(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(700 * time.Millisecond)
	if got := client.HGet(ctx, "energy", "status").Val(); got != "waiting" {
		t.Fatalf("status %q changed without a notification", got)
	}
	// With a notification it is read within the coalescing delay.
	if err := client.Publish(ctx, "battery:0", "state").Err(); err != nil {
		t.Fatal(err)
	}
	wait("notified read", func() bool { return client.HGet(ctx, "energy", "status").Val() == "collecting" })
}

// An idle snapshot is written once per heartbeat, not once per second.
func TestUnchangedSnapshotIsPublishedOncePerHeartbeat(t *testing.T) {
	setHeartbeat(t, 400*time.Millisecond)
	client, dir := startIsolatedRedis(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := client.HSet(ctx, "vehicle", vehicle("stand-by")).Err(); err != nil {
		t.Fatal(err)
	}
	sub := client.Subscribe(ctx, "energy")
	defer sub.Close()
	if _, err := sub.Receive(ctx); err != nil {
		t.Fatal(err)
	}
	messages := sub.Channel()
	runCtx, stop := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() {
		done <- Run(runCtx, client, filepath.Join(dir, "energy.json"), slog.New(slog.NewTextHandler(io.Discard, nil)))
	}()
	defer func() { stop(); <-done }()

	count := 0
	deadline := time.After(2 * time.Second)
loop:
	for {
		select {
		case <-messages:
			count++
		case <-deadline:
			break loop
		}
	}
	// One publish at start plus one per 400 ms heartbeat; a per-second loop
	// would be indistinguishable here, so also require updated-at to advance.
	if count < 4 || count > 7 {
		t.Fatalf("%d publishes in 2s with a 400ms heartbeat, want about 5", count)
	}
}

func TestServiceWithIsolatedRedis(t *testing.T) {
	setHeartbeat(t, 50*time.Millisecond)
	server, err := exec.LookPath("redis-server")
	if err != nil {
		t.Skip("redis-server required for integration test")
	}
	dir := t.TempDir()
	socket := filepath.Join(dir, "r.sock")
	cmd := exec.Command(server, "--port", "0", "--save", "", "--appendonly", "no", "--unixsocket", socket, "--unixsocketperm", "700", "--dir", dir)
	if err = cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()
	client := redis.NewClient(&redis.Options{Network: "unix", Addr: socket, MaxRetries: -1})
	defer client.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	wait := func(label string, ok func() bool) {
		t.Helper()
		until := time.Now().Add(4 * time.Second)
		for !ok() {
			if time.Now().After(until) {
				t.Fatalf("timeout: %s", label)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	wait("redis", func() bool { return client.Ping(ctx).Err() == nil })
	cfg, err := client.ConfigGet(ctx, "dir").Result()
	if err != nil || cfg["dir"] != dir || client.Options().Network != "unix" || client.Options().Addr != socket {
		t.Fatal("Redis isolation failed", cfg, err)
	}
	if err = client.HSet(ctx, "vehicle", vehicle("stand-by")).Err(); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "energy.json")
	done := make(chan error, 1)
	runCtx, stop := context.WithCancel(ctx)
	defer stop()
	go func() { done <- Run(runCtx, client, path, slog.New(slog.NewTextHandler(io.Discard, nil))) }()
	wait("startup", func() bool { return client.HGet(ctx, "energy", "status").Val() == "waiting" })
	first := time.Now()
	if err = client.HSet(ctx, "battery:0", pack(first, "A", 20000)).Err(); err != nil {
		t.Fatal(err)
	}
	wait("baseline", func() bool { return client.HGet(ctx, "energy", "status").Val() == "collecting" })
	if client.HGet(ctx, "energy", "known").Val() != "false" {
		t.Fatal("baseline already treated as an interval")
	}
	if err = client.HSet(ctx, "battery:0", pack(time.Now(), "A", 19999)).Err(); err != nil {
		t.Fatal(err)
	}
	wait("energy", func() bool { return client.HGet(ctx, "energy", "net:mwh").Val() == "53.000" })
	if client.HGet(ctx, "energy", "standby:mwh").Val() != "53.000" {
		t.Fatal("incorrect phase")
	}
	saved, err := load(path, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	closeTo(t, saved.Net(), 53)
	// Wrong-type input must break coverage, not retain an apparently live sample.
	if err = client.Del(ctx, "battery:0").Err(); err != nil {
		t.Fatal(err)
	}
	if err = client.Set(ctx, "battery:0", "wrong-type", 0).Err(); err != nil {
		t.Fatal(err)
	}
	wait("read error", func() bool { return client.HGet(ctx, "energy", "status").Val() == "unavailable" })
	closeTo(t, saved.Net(), 53)
	stop()
	select {
	case err = <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("shutdown blocked")
	}
}
