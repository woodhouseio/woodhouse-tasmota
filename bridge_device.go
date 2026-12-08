package main

import (
	"context"
	"sync"
	"time"

	"github.com/jimjibone/log"
	"github.com/jimjibone/wh/v2/bridges"
	"github.com/jimjibone/wh/v2/bridges/services"
	"github.com/jimjibone/wh/v2/types"
	clientsapi "github.com/jimjibone/woodhouse-api/go/v2/clients"
)

// The recent list keeps at most this many entries, none older than recentAge.
const (
	recentMax = 10
	recentAge = 24 * time.Hour
)

// BridgeDevice represents the bridge itself as a BRIDGE device with a pairing
// service, so a network sweep can be started from Woodhouse. The pairing
// service has no features: there is no timed window (a sweep ends by itself)
// and no code entry.
//
//   - start begins a sweep in the background, ignoring the miss-triggered
//     rate limit, and fails if one is running.
//   - stop cancels a running sweep.
//   - state is busy while any sweep runs, else idle.
//   - last_error is set when a sweep could not run at all, and cleared by the
//     next sweep that does.
//   - recent lists devices a sweep added or found at a new IP, newest first,
//     at most 10 and at most 24 hours old, in memory.
//   - paired{device_id, name} is emitted for each newly added device.
type BridgeDevice struct {
	log     *log.Context
	ctx     context.Context // outlives a start request: the sweep runs on it
	disc    *Discovery
	now     func() time.Time
	dev     *bridges.Device
	pairing *services.Pairing

	stateMu sync.Mutex // orders reads of disc state with the Sets below

	mu     sync.Mutex
	recent []types.PairingRecentItem // newest first
}

// NewBridgeDevice builds the bridge device and hooks it up to the discovery.
// Sweeps started from Woodhouse run on ctx.
func NewBridgeDevice(ctx context.Context, disc *Discovery) *BridgeDevice {
	id, _ := bridges.DeviceID("tasmota", "bridge")
	return newBridgeDevice(ctx, bridges.NewDevice(id, clientsapi.Device_BRIDGE), disc, time.Now)
}

func newBridgeDevice(ctx context.Context, whdev *bridges.Device, disc *Discovery, now func() time.Time) *BridgeDevice {
	b := &BridgeDevice{
		log:     log.NewContext(log.DefaultLogger, whdev.ID(), log.DebugLevel),
		ctx:     ctx,
		disc:    disc,
		now:     now,
		dev:     whdev,
		pairing: services.NewPairing(""),
	}
	b.dev.Info.Name.Set("Tasmota Bridge")
	b.dev.Info.Model.Set("Tasmota Bridge")
	b.dev.AddService(b.pairing)
	b.pairing.SetRecent(nil)
	b.pairing.OnStart(func(types.PairingStartParams) (types.PairingStartResult, error) {
		return types.PairingStartResult{}, disc.StartSweep(b.ctx)
	})
	b.pairing.OnStop(func() error {
		disc.Cancel()
		return nil
	})
	disc.onChange = b.sync
	disc.onDevice = b.record
	b.sync()
	return b
}

func (b *BridgeDevice) Device() *bridges.Device { return b.dev }

// sync publishes the sweep state and last error.
func (b *BridgeDevice) sync() {
	b.stateMu.Lock()
	defer b.stateMu.Unlock()
	state := "idle"
	if b.disc.Running() {
		state = "busy"
	}
	b.pairing.State.Set(state)
	b.pairing.LastError.Set(b.disc.LastError())
}

// record adds a found device to the recent list and emits paired for a new
// one. A device found at a new IP is only listed.
func (b *BridgeDevice) record(ev DiscoveryEvent) {
	entry := types.PairingRecentItem{
		DeviceID: ev.DeviceID,
		State:    "paired",
		Time:     ev.Time.Truncate(time.Second),
	}
	var name *string
	if ev.Name != "" {
		n := ev.Name
		name = &n
		entry.Name = &n
	}

	b.mu.Lock()
	b.recent = append([]types.PairingRecentItem{entry}, b.recent...)
	now := b.now()
	kept := b.recent[:0]
	for _, r := range b.recent {
		if len(kept) < recentMax && now.Sub(r.Time) <= recentAge {
			kept = append(kept, r)
		}
	}
	b.recent = kept
	b.pairing.SetRecent(append([]types.PairingRecentItem(nil), b.recent...))
	b.mu.Unlock()

	if ev.Added {
		if err := b.pairing.EmitPaired(types.PairingPairedEvent{DeviceID: ev.DeviceID, Name: name}); err != nil {
			b.log.Errorf("failed to emit paired: %s", err)
		}
	}
}
