package main

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/jimjibone/wh/v2/bridges"
	clientsapi "github.com/jimjibone/woodhouse-api/go/v2/clients"
)

func mustPrefix(t *testing.T, s string) netip.Prefix {
	t.Helper()
	p, err := netip.ParsePrefix(s)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func hostStrings(hosts []netip.Addr) []string {
	out := make([]string, len(hosts))
	for i, h := range hosts {
		out[i] = h.String()
	}
	return out
}

func TestEnumerateHostsSlash24(t *testing.T) {
	hosts := enumerateHosts([]netip.Prefix{mustPrefix(t, "192.0.2.10/24")}, nil)
	if len(hosts) != 253 {
		t.Fatalf("got %d hosts, want 253 (254 minus own address)", len(hosts))
	}
	got := hostStrings(hosts)
	for _, bad := range []string{"192.0.2.0", "192.0.2.255", "192.0.2.10"} {
		if slices.Contains(got, bad) {
			t.Errorf("%s should be skipped", bad)
		}
	}
	if got[0] != "192.0.2.1" || got[len(got)-1] != "192.0.2.254" {
		t.Errorf("range %s..%s", got[0], got[len(got)-1])
	}
}

func TestEnumerateHostsCapsShortPrefixTo24(t *testing.T) {
	hosts := enumerateHosts([]netip.Prefix{mustPrefix(t, "198.51.100.77/23")}, nil)
	if len(hosts) != 253 {
		t.Fatalf("got %d hosts, want 253", len(hosts))
	}
	got := hostStrings(hosts)
	if got[0] != "198.51.100.1" || got[len(got)-1] != "198.51.100.254" {
		t.Errorf("range %s..%s: not the /24 around the address", got[0], got[len(got)-1])
	}
	if slices.Contains(got, "198.51.100.77") {
		t.Error("own address should be skipped")
	}
}

func TestEnumerateHostsSlash30(t *testing.T) {
	hosts := enumerateHosts([]netip.Prefix{mustPrefix(t, "192.0.2.5/30")}, nil)
	if got := hostStrings(hosts); !slices.Equal(got, []string{"192.0.2.6"}) {
		t.Fatalf("got %v, want only the other host", got)
	}
}

func TestEnumerateHostsDedupesAndSkipsAllOwnAddresses(t *testing.T) {
	ifaces := []netip.Prefix{
		mustPrefix(t, "192.0.2.1/30"),
		mustPrefix(t, "192.0.2.2/30"), // second address on the same network
	}
	extra := []netip.Prefix{mustPrefix(t, "192.0.2.0/29")}
	got := hostStrings(enumerateHosts(ifaces, extra))
	// Hosts of /29: .1-.6; .1 and .2 are own.
	if !slices.Equal(got, []string{"192.0.2.3", "192.0.2.4", "192.0.2.5", "192.0.2.6"}) {
		t.Fatalf("got %v", got)
	}
}

func TestEnumerateHostsExtraRange(t *testing.T) {
	got := hostStrings(enumerateHosts(nil, []netip.Prefix{mustPrefix(t, "198.51.100.8/29")}))
	want := []string{"198.51.100.9", "198.51.100.10", "198.51.100.11", "198.51.100.12", "198.51.100.13", "198.51.100.14"}
	if !slices.Equal(got, want) {
		t.Fatalf("got %v", got)
	}
}

func TestParseScanCIDRs(t *testing.T) {
	got, err := ParseScanCIDRs([]string{"192.0.2.0/24", "198.51.100.0/22", "192.0.2.77/30"})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 || got[2].String() != "192.0.2.76/30" {
		t.Errorf("got %v (host bits should be masked off)", got)
	}
	for _, bad := range []string{"198.51.100.0/21", "10.0.0.0/8", "2001:db8::/64", "192.0.2.1", "nonsense"} {
		if _, err := ParseScanCIDRs([]string{bad}); err == nil {
			t.Errorf("%q should be rejected", bad)
		}
	}
}

// fakeClock is a clock the tests move by hand.
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func newFakeClock() *fakeClock {
	return &fakeClock{t: time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

// discHarness is a Discovery with a fake network: no sockets, a hand-moved
// clock and in-line background work.
type discHarness struct {
	t     *testing.T
	disc  *Discovery
	clock *fakeClock

	mu       sync.Mutex
	network  map[string]string // ip -> status json
	probes   int
	saved    []map[string]string
	events   []DiscoveryEvent
	polledAt map[string][]string // mac -> ips polled
	block    chan struct{}       // if set, probes wait on it
	hosts    []netip.Addr
	enumErr  error
}

const statusTemplate = `{"Status": {"FriendlyName": [%q], "Topic": "t"}, "StatusNET": {"Mac": %q}, "StatusSTS": {"POWER": "ON"}}`

func statusJSON(name, mac string) string { return fmt.Sprintf(statusTemplate, name, mac) }

func newDiscHarness(t *testing.T, known map[string]string) *discHarness {
	t.Helper()
	h := &discHarness{
		t:        t,
		clock:    newFakeClock(),
		network:  make(map[string]string),
		polledAt: make(map[string][]string),
	}
	for i := 1; i <= 254; i++ {
		h.hosts = append(h.hosts, netip.AddrFrom4([4]byte{192, 0, 2, byte(i)}))
	}
	newDev := func(mac, ip string) (*TasmotaDevice, error) {
		dev, err := newTasmotaDevice(func(d *bridges.Device) error {
			d.Init(func(*clientsapi.Device) {})
			t.Cleanup(d.Close)
			return nil
		}, mac, ip, (&fakeTasmota{}).command)
		if err != nil {
			return nil, err
		}
		dev.getStatus = func(_ context.Context, ip string) (*StatusResponse, error) {
			h.mu.Lock()
			h.polledAt[mac] = append(h.polledAt[mac], ip)
			raw, ok := h.network[ip]
			h.mu.Unlock()
			if !ok {
				return nil, errors.New("no route")
			}
			return parseStatus(t, raw), nil
		}
		return dev, nil
	}
	h.disc = NewDiscovery(DiscoveryConfig{
		Endpoints: known,
		Save: func(m map[string]string) error {
			h.mu.Lock()
			defer h.mu.Unlock()
			h.saved = append(h.saved, m)
			return nil
		},
		NewDevice: newDev,
		Enumerate: func() ([]netip.Addr, error) {
			h.mu.Lock()
			defer h.mu.Unlock()
			return h.hosts, h.enumErr
		},
		Probe: func(ctx context.Context, ip string) (*StatusResponse, error) {
			h.mu.Lock()
			h.probes++
			block := h.block
			raw, ok := h.network[ip]
			h.mu.Unlock()
			if block != nil {
				select {
				case <-block:
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}
			if !ok {
				return nil, errors.New("connection refused")
			}
			if raw == "not json" {
				return nil, errors.New("invalid character")
			}
			return parseStatus(t, raw), nil
		},
		Now:   h.clock.Now,
		Spawn: func(f func()) { f() },
	})
	h.disc.onDevice = func(ev DiscoveryEvent) {
		h.mu.Lock()
		defer h.mu.Unlock()
		h.events = append(h.events, ev)
	}
	for mac, ip := range known {
		dev, err := newDev(mac, ip)
		if err != nil {
			t.Fatal(err)
		}
		h.disc.AddKnown(mac, dev)
	}
	return h
}

func (h *discHarness) endpoints() map[string]string {
	h.disc.mu.Lock()
	defer h.disc.mu.Unlock()
	out := make(map[string]string)
	for k, v := range h.disc.endpoints {
		out[k] = v
	}
	return out
}

func (h *discHarness) health(mac string) deviceHealth {
	h.disc.mu.Lock()
	defer h.disc.mu.Unlock()
	return *h.disc.health[mac]
}

func TestSweepMerge(t *testing.T) {
	h := newDiscHarness(t, map[string]string{
		"aabbcc000001": "192.0.2.10", // unchanged
		"aabbcc000004": "192.0.2.40", // will move
	})
	h.network["192.0.2.10"] = statusJSON("Same", "AA:BB:CC:00:00:01")
	h.network["192.0.2.20"] = statusJSON("Brand New", "AA:BB:CC:00:00:02")
	h.network["192.0.2.41"] = statusJSON("Mover", "AA:BB:CC:00:00:04")
	h.network["192.0.2.50"] = "not json"
	h.network["192.0.2.60"] = statusJSON("No Mac", "")

	if err := h.disc.Sweep(context.Background()); err != nil {
		t.Fatal(err)
	}

	want := map[string]string{
		"aabbcc000001": "192.0.2.10",
		"aabbcc000002": "192.0.2.20",
		"aabbcc000004": "192.0.2.41",
	}
	got := h.endpoints()
	if len(got) != len(want) {
		t.Fatalf("endpoints %v, want %v", got, want)
	}
	for mac, ip := range want {
		if got[mac] != ip {
			t.Errorf("endpoint %s = %q, want %q", mac, got[mac], ip)
		}
	}
	if n := len(h.saved); n != 2 {
		t.Errorf("store saved %d times, want 2 (new + moved)", n)
	} else if !maps2Equal(h.saved[n-1], want) {
		t.Errorf("last save %v, want %v", h.saved[n-1], want)
	}

	if len(h.events) != 2 {
		t.Fatalf("events %+v, want 2", h.events)
	}
	byID := map[string]DiscoveryEvent{}
	for _, ev := range h.events {
		byID[ev.DeviceID] = ev
	}
	if ev := byID["tasmotaaabbcc000002"]; !ev.Added || ev.Name != "Brand New" {
		t.Errorf("new device event %+v", ev)
	}
	if ev := byID["tasmotaaabbcc000004"]; ev.Added || ev.Name != "Mover" {
		t.Errorf("moved device event %+v", ev)
	}

	// The new device is built and polled; the moved one is polled at its
	// new address.
	devs := h.disc.Devices()
	if len(devs) != 3 {
		t.Fatalf("%d devices, want 3", len(devs))
	}
	for _, dev := range devs {
		if dev.mac == "aabbcc000002" && dev.dev == nil {
			t.Error("new device should be built from the sweep's status")
		}
		if dev.mac == "aabbcc000004" {
			if dev.IP() != "192.0.2.41" {
				t.Errorf("moved device IP %s", dev.IP())
			}
			dev.PollStatus(context.Background())
			if ips := h.polledAt["aabbcc000004"]; len(ips) != 1 || ips[0] != "192.0.2.41" {
				t.Errorf("moved device polled at %v", ips)
			}
		}
	}

	// A second sweep with nothing changed saves and reports nothing.
	h.events = nil
	h.saved = nil
	if err := h.disc.Sweep(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(h.events) != 0 || len(h.saved) != 0 {
		t.Errorf("unchanged sweep: events %v, saves %d", h.events, len(h.saved))
	}
}

func maps2Equal(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

func TestSweepEnumerateErrorIsLastError(t *testing.T) {
	h := newDiscHarness(t, nil)
	h.enumErr = errors.New("no usable interfaces")
	if err := h.disc.Sweep(context.Background()); err == nil {
		t.Fatal("want an error")
	}
	if h.disc.LastError() == "" || h.disc.Running() {
		t.Errorf("last error %q, running %v", h.disc.LastError(), h.disc.Running())
	}
	h.enumErr = nil
	if err := h.disc.Sweep(context.Background()); err != nil {
		t.Fatal(err)
	}
	if h.disc.LastError() != "" {
		t.Errorf("last error %q should be cleared", h.disc.LastError())
	}
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestOnlyOneSweepAtATime(t *testing.T) {
	h := newDiscHarness(t, nil)
	h.block = make(chan struct{})
	h.disc.spawn = func(f func()) { go f() }

	done := make(chan error, 1)
	go func() { done <- h.disc.Sweep(context.Background()) }()
	waitFor(t, "sweep to start", h.disc.Running)

	if err := h.disc.Sweep(context.Background()); !errors.Is(err, errScanRunning) {
		t.Errorf("second Sweep: %v", err)
	}
	if err := h.disc.StartSweep(context.Background()); !errors.Is(err, errScanRunning) || err.Error() != "scan already running" {
		t.Errorf("StartSweep during a sweep: %v", err)
	}
	// A miss-triggered request while running is a no-op.
	h.disc.recordPoll("aabbcc000001", false) // unknown device: ignored
	if h.disc.CheckLost(context.Background()) {
		t.Error("CheckLost should not start a sweep while one runs")
	}

	close(h.block)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if h.disc.Running() {
		t.Error("still running after the sweep finished")
	}
	if err := h.disc.Sweep(context.Background()); err != nil {
		t.Errorf("sweep after the first finished: %v", err)
	}
}

func TestCancelStopsSweep(t *testing.T) {
	h := newDiscHarness(t, nil)
	h.block = make(chan struct{}) // never released: only cancel ends it
	h.disc.spawn = func(f func()) { go f() }

	if err := h.disc.StartSweep(context.Background()); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "probes to block", func() bool {
		h.mu.Lock()
		defer h.mu.Unlock()
		return h.probes > 0
	})
	h.disc.Cancel()
	waitFor(t, "sweep to end", func() bool { return !h.disc.Running() })
	if h.disc.LastError() != "" {
		t.Errorf("a cancelled sweep is not an error: %q", h.disc.LastError())
	}
	h.disc.Cancel() // no-op when idle
}

const lostMAC = "aabbcc000001"

// lostHarness has one known device that is never found on the network.
func lostHarness(t *testing.T) *discHarness {
	h := newDiscHarness(t, map[string]string{lostMAC: "192.0.2.10"})
	h.hosts = h.hosts[:4] // keep sweeps tiny
	return h
}

func TestMissTriggeredSweepNeedsSixtySecondsOfFailure(t *testing.T) {
	h := lostHarness(t)
	ctx := context.Background()

	h.disc.recordPoll(lostMAC, false)
	h.clock.Advance(59 * time.Second)
	h.disc.recordPoll(lostMAC, false)
	if h.disc.CheckLost(ctx) {
		t.Fatal("59s of failures is not lost")
	}
	h.clock.Advance(time.Second)
	if !h.disc.CheckLost(ctx) {
		t.Fatal("60s of failures is lost")
	}
}

func TestMissTriggeredSweepRateLimitDefers(t *testing.T) {
	h := lostHarness(t)
	ctx := context.Background()

	// Any sweep counts, here a startup sweep.
	if err := h.disc.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	h.disc.recordPoll(lostMAC, false)
	h.clock.Advance(2 * time.Minute)
	h.disc.recordPoll(lostMAC, false)
	if h.disc.CheckLost(ctx) {
		t.Fatal("a sweep started 2 minutes ago blocks a miss-triggered one")
	}
	h.clock.Advance(57 * time.Minute) // 59 minutes since the sweep
	if h.disc.CheckLost(ctx) {
		t.Fatal("still inside the hour")
	}
	h.clock.Advance(time.Minute)
	if !h.disc.CheckLost(ctx) {
		t.Fatal("the deferred sweep should run once the hour has passed")
	}
	// That sweep is itself now the one that rate-limits the next.
	h.clock.Advance(30 * time.Minute)
	if h.disc.CheckLost(ctx) {
		t.Fatal("miss-triggered sweeps are limited to one an hour")
	}
}

func TestGiveUpAfterThreeMissesAndResetOnRecovery(t *testing.T) {
	h := lostHarness(t)
	ctx := context.Background()
	h.disc.recordPoll(lostMAC, false)
	h.clock.Advance(lostAfter)

	for i := 1; i <= 2; i++ {
		if !h.disc.CheckLost(ctx) {
			t.Fatalf("sweep %d should start", i)
		}
		if h.health(lostMAC).misses != i || h.health(lostMAC).gaveUp {
			t.Fatalf("after sweep %d: %+v", i, h.health(lostMAC))
		}
		h.clock.Advance(time.Hour)
	}

	// Recovery resets the counter...
	h.disc.recordPoll(lostMAC, true)
	if hl := h.health(lostMAC); hl.misses != 0 || !hl.failSince.IsZero() {
		t.Fatalf("not reset: %+v", hl)
	}
	// ...so it takes three more misses to give up.
	h.disc.recordPoll(lostMAC, false)
	h.clock.Advance(lostAfter)
	for i := 1; i <= 3; i++ {
		if !h.disc.CheckLost(ctx) {
			t.Fatalf("sweep %d after recovery should start", i)
		}
		h.clock.Advance(time.Hour)
	}
	if hl := h.health(lostMAC); hl.misses != 3 || !hl.gaveUp {
		t.Fatalf("should have given up: %+v", hl)
	}
	if h.disc.CheckLost(ctx) {
		t.Fatal("no miss-triggered sweeps after giving up")
	}
	// Periodic and manual sweeps still run.
	if err := h.disc.Sweep(ctx); err != nil {
		t.Fatal(err)
	}

	// It answering a poll again re-arms it.
	h.disc.recordPoll(lostMAC, true)
	if hl := h.health(lostMAC); hl.gaveUp || hl.misses != 0 {
		t.Fatalf("not re-armed: %+v", hl)
	}
}

func TestMissSweepThatSeesTheDeviceIsNotAMiss(t *testing.T) {
	h := lostHarness(t)
	h.network["192.0.2.3"] = statusJSON("Lost", "AA:BB:CC:00:00:01") // moved to a host in the sweep
	h.disc.recordPoll(lostMAC, false)
	h.clock.Advance(lostAfter)

	if !h.disc.CheckLost(context.Background()) {
		t.Fatal("sweep should start")
	}
	if hl := h.health(lostMAC); hl.misses != 0 {
		t.Errorf("found device counted as a miss: %+v", hl)
	}
	if got := h.endpoints()[lostMAC]; got != "192.0.2.3" {
		t.Errorf("endpoint %s, want the new IP", got)
	}
}

func TestPollAllRecordsFailuresAndTriggersSweep(t *testing.T) {
	h := lostHarness(t)
	ctx := context.Background()
	h.disc.PollAll(ctx) // network is empty: the device fails
	if h.health(lostMAC).failSince.IsZero() {
		t.Fatal("failure not recorded")
	}
	before := h.probes
	h.clock.Advance(lostAfter)
	h.disc.PollAll(ctx)
	if h.probes == before {
		t.Error("a lost device should have triggered a sweep")
	}
	h.network["192.0.2.10"] = statusJSON("Back", "AA:BB:CC:00:00:01")
	h.disc.PollAll(ctx)
	if !h.health(lostMAC).failSince.IsZero() {
		t.Error("answering poll should clear the failure")
	}
}

func newTestBridgeDevice(t *testing.T, h *discHarness) *BridgeDevice {
	t.Helper()
	id, _ := bridges.DeviceID("tasmota", "bridge")
	b := newBridgeDevice(context.Background(), bridges.NewDevice(id, clientsapi.Device_BRIDGE), h.disc, h.clock.Now)
	t.Cleanup(b.Device().Close)
	return b
}

func invokePairing(b *BridgeDevice, command string) error {
	_, err := b.pairing.HandleAction(&clientsapi.ActionRequest{
		ServiceId: "pairing",
		Action:    &clientsapi.ActionRequest_Command{Command: &clientsapi.CommandAction{Id: command}},
	}, nil)
	return err
}

func TestBridgeDevicePairingStateStartStop(t *testing.T) {
	h := newDiscHarness(t, nil)
	h.disc.spawn = func(f func()) { go f() }
	b := newTestBridgeDevice(t, h)

	if id := b.Device().ID(); id != "tasmotabridge" {
		t.Errorf("device id %q", id)
	}
	if got := b.pairing.State.Get(); got != "idle" {
		t.Fatalf("state %q, want idle", got)
	}
	if b.pairing.HasFeature("timed_window") || b.pairing.HasFeature("code_entry") {
		t.Error("pairing should have no features")
	}

	h.block = make(chan struct{})
	if err := invokePairing(b, "start"); err != nil {
		t.Fatal(err)
	}
	if got := b.pairing.State.Get(); got != "busy" {
		t.Errorf("state %q, want busy while sweeping", got)
	}
	if err := invokePairing(b, "start"); err == nil || err.Error() != "scan already running" {
		t.Errorf("second start: %v", err)
	}
	if err := invokePairing(b, "stop"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "idle after stop", func() bool { return b.pairing.State.Get() == "idle" })
	if err := invokePairing(b, "stop"); err != nil {
		t.Errorf("stop when idle: %v", err)
	}

	// A sweep that completes also returns to idle.
	h.block = nil
	if err := invokePairing(b, "start"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "idle after sweep", func() bool { return b.pairing.State.Get() == "idle" })
}

func TestBridgeDeviceLastError(t *testing.T) {
	h := newDiscHarness(t, nil)
	b := newTestBridgeDevice(t, h)
	h.enumErr = errors.New("no usable interfaces")
	_ = h.disc.Sweep(context.Background())
	if got := b.pairing.LastError.Get(); got != "no usable interfaces" {
		t.Errorf("last_error %q", got)
	}
	h.enumErr = nil
	_ = h.disc.Sweep(context.Background())
	if got := b.pairing.LastError.Get(); got != "" {
		t.Errorf("last_error %q should be cleared", got)
	}
}

func TestBridgeDeviceRecentFromSweep(t *testing.T) {
	h := newDiscHarness(t, map[string]string{"aabbcc000004": "192.0.2.40"})
	b := newTestBridgeDevice(t, h)
	h.network["192.0.2.20"] = statusJSON("Brand New", "AA:BB:CC:00:00:02")
	h.network["192.0.2.41"] = statusJSON("Mover", "AA:BB:CC:00:00:04")
	if err := h.disc.Sweep(context.Background()); err != nil {
		t.Fatal(err)
	}
	recent := b.pairing.RecentItems()
	if len(recent) != 2 {
		t.Fatalf("recent %+v, want the new and the moved device", recent)
	}
	ids := []string{recent[0].DeviceID, recent[1].DeviceID}
	slices.Sort(ids)
	if !slices.Equal(ids, []string{"tasmotaaabbcc000002", "tasmotaaabbcc000004"}) {
		t.Errorf("recent ids %v", ids)
	}
	for _, r := range recent {
		if r.State != "paired" || r.Name == nil || *r.Name == "" {
			t.Errorf("recent entry %+v", r)
		}
	}
}

func TestBridgeDeviceRecentCappedAndAged(t *testing.T) {
	h := newDiscHarness(t, nil)
	b := newTestBridgeDevice(t, h)
	start := h.clock.Now()

	// Entries already older than 24h are dropped as soon as they are recorded.
	b.record(DiscoveryEvent{DeviceID: "tasmotaold", Added: true, Time: start.Add(-25 * time.Hour)})
	if n := len(b.pairing.RecentItems()); n != 0 {
		t.Fatalf("stale entry kept: %d", n)
	}

	for i := 0; i < 12; i++ {
		b.record(DiscoveryEvent{DeviceID: fmt.Sprintf("tasmota%02d", i), Name: "x", Added: i%2 == 0, Time: start.Add(time.Duration(i) * time.Minute)})
	}
	recent := b.pairing.RecentItems()
	if len(recent) != 10 {
		t.Fatalf("got %d recent entries, want 10", len(recent))
	}
	if recent[0].DeviceID != "tasmota11" || recent[9].DeviceID != "tasmota02" {
		t.Errorf("order: first %s, last %s", recent[0].DeviceID, recent[9].DeviceID)
	}

	// Time passes: the older entries age out when the next one is recorded.
	h.clock.Advance(24*time.Hour + 5*time.Minute + 30*time.Second)
	b.record(DiscoveryEvent{DeviceID: "tasmotanew", Added: true, Time: h.clock.Now()})
	recent = b.pairing.RecentItems()
	// Entries 0..5 are older than 24h now (minute i < 5.5); 6..11 and the
	// new one stay.
	if len(recent) != 7 || recent[0].DeviceID != "tasmotanew" || recent[6].DeviceID != "tasmota06" {
		var ids []string
		for _, r := range recent {
			ids = append(ids, r.DeviceID)
		}
		t.Errorf("after ageing: %v", ids)
	}
}
