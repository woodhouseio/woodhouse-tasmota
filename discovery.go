package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"sync"
	"time"

	"github.com/jimjibone/log"
)

const (
	// probeWorkers bounds how many hosts a sweep probes at once.
	probeWorkers = 32

	// lostAfter is how long a known device must fail consecutive polls to
	// count as lost.
	lostAfter = 60 * time.Second
	// missSweepInterval is the minimum time between the start of any sweep
	// and a miss-triggered one, so a device that is simply switched off
	// cannot make the bridge sweep the network over and over.
	missSweepInterval = time.Hour
	// missSweepLimit is how many miss-triggered sweeps may fail to find a
	// lost device before it is left to periodic and manual sweeps.
	missSweepLimit = 3

	// maxScanBits is the shortest prefix --scan-cidr accepts (/22 is 1024
	// addresses): bigger ranges take too long and are rarely intended.
	maxScanBits = 22
	// minIfaceBits is the shortest prefix swept for an interface address.
	// A bigger network is cut down to the /24 around the address so a /16
	// LAN does not mean 65k probes.
	minIfaceBits = 24
)

var errScanRunning = errors.New("scan already running")

// ParseScanCIDRs parses the --scan-cidr values. Only IPv4 ranges of /22 or
// smaller are accepted.
func ParseScanCIDRs(values []string) ([]netip.Prefix, error) {
	var out []netip.Prefix
	for _, v := range values {
		p, err := netip.ParsePrefix(v)
		if err != nil {
			return nil, fmt.Errorf("invalid scan range %q: %w", v, err)
		}
		if !p.Addr().Is4() {
			return nil, fmt.Errorf("scan range %q: only IPv4 is supported", v)
		}
		if p.Bits() < maxScanBits {
			return nil, fmt.Errorf("scan range %q is too large: the largest allowed is /%d", v, maxScanBits)
		}
		out = append(out, p.Masked())
	}
	return out, nil
}

// interfaceAddrs lists the IPv4 addresses (with their prefix length) of the up,
// non-loopback interfaces.
func interfaceAddrs() ([]netip.Prefix, error) {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil, err
	}
	var out []netip.Prefix
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			ipnet, ok := a.(*net.IPNet)
			if !ok {
				continue
			}
			addr, ok := netip.AddrFromSlice(ipnet.IP)
			if !ok {
				continue
			}
			addr = addr.Unmap()
			if !addr.Is4() {
				continue
			}
			ones, _ := ipnet.Mask.Size()
			out = append(out, netip.PrefixFrom(addr, ones))
		}
	}
	return out, nil
}

// enumerateHosts lists the hosts to probe, sorted and without duplicates.
// ifaces are the bridge's own interface addresses: each one's network is swept
// (capped at the /24 around the address) and the addresses themselves are
// skipped. extra are additional ranges (already validated). Network and
// broadcast addresses are skipped.
func enumerateHosts(ifaces, extra []netip.Prefix) []netip.Addr {
	own := make(map[netip.Addr]bool, len(ifaces))
	var nets []netip.Prefix
	for _, p := range ifaces {
		own[p.Addr()] = true
		if p.Bits() < minIfaceBits {
			p = netip.PrefixFrom(p.Addr(), minIfaceBits)
		}
		nets = append(nets, p.Masked())
	}
	nets = append(nets, extra...)

	seen := make(map[netip.Addr]bool)
	var hosts []netip.Addr
	for _, n := range nets {
		n = n.Masked()
		for a := n.Addr(); a.IsValid() && n.Contains(a); a = a.Next() {
			// A /31 or /32 has no network or broadcast address.
			if n.Bits() <= 30 && (a == n.Addr() || !n.Contains(a.Next())) {
				continue
			}
			if own[a] || seen[a] {
				continue
			}
			seen[a] = true
			hosts = append(hosts, a)
		}
	}
	slices.SortFunc(hosts, func(a, b netip.Addr) int { return a.Compare(b) })
	return hosts
}

// probeFunc asks the host at ip for its Status 0.
type probeFunc func(ctx context.Context, ip string) (*StatusResponse, error)

// DiscoveryEvent reports a device a sweep added or found at a new IP.
type DiscoveryEvent struct {
	DeviceID string
	Name     string // may be empty
	Added    bool   // true for a new device, false for one that moved
	Time     time.Time
}

// DiscoveryConfig configures a Discovery. Zero values for the optional
// fields give the real behaviour.
type DiscoveryConfig struct {
	// Endpoints is the known MAC -> IP map; it is copied.
	Endpoints map[string]string
	// Save persists the endpoints map. It is called with the lock held.
	Save func(map[string]string) error
	// NewDevice creates a device for a MAC and IP.
	NewDevice func(mac, ip string) (*TasmotaDevice, error)

	// Extra are additional ranges to sweep.
	Extra []netip.Prefix

	// Optional, for tests.
	Enumerate func() ([]netip.Addr, error)
	Probe     probeFunc
	Now       func() time.Time
	// Spawn runs background work; defaults to a goroutine.
	Spawn func(func())
}

// deviceHealth tracks consecutive poll failures of one known device.
type deviceHealth struct {
	failSince time.Time // zero while the device answers polls
	misses    int       // miss-triggered sweeps that did not find it
	gaveUp    bool
}

// Discovery owns the set of known devices and finds new ones (or moved ones)
// by probing the local network. The poll loop and sweeps run concurrently, so
// everything below mu is guarded by it.
type Discovery struct {
	log       *log.Context
	now       func() time.Time
	enumerate func() ([]netip.Addr, error)
	probe     probeFunc
	newDevice func(mac, ip string) (*TasmotaDevice, error)
	save      func(map[string]string) error
	spawn     func(func())

	// Hooks, set before the first sweep. onChange is called without mu held
	// whenever the running state or last error may have changed; onDevice
	// when a sweep added or moved a device.
	onChange func()
	onDevice func(DiscoveryEvent)

	mu        sync.Mutex
	devices   map[string]*TasmotaDevice // key=mac
	endpoints map[string]string         // key=mac, value=ip
	health    map[string]*deviceHealth
	running   bool
	cancel    context.CancelFunc
	lastStart time.Time
	lastErr   string
}

func NewDiscovery(cfg DiscoveryConfig) *Discovery {
	d := &Discovery{
		log:       log.NewContext(log.DefaultLogger, "discovery", log.DebugLevel),
		now:       cfg.Now,
		enumerate: cfg.Enumerate,
		probe:     cfg.Probe,
		newDevice: cfg.NewDevice,
		save:      cfg.Save,
		spawn:     cfg.Spawn,
		devices:   make(map[string]*TasmotaDevice),
		endpoints: make(map[string]string, len(cfg.Endpoints)),
		health:    make(map[string]*deviceHealth),
	}
	for mac, ip := range cfg.Endpoints {
		d.endpoints[mac] = ip
	}
	if d.now == nil {
		d.now = time.Now
	}
	if d.spawn == nil {
		d.spawn = func(f func()) { go f() }
	}
	if d.probe == nil {
		d.probe = func(ctx context.Context, ip string) (*StatusResponse, error) { return GetStatus(ctx, ip, false) }
	}
	if d.save == nil {
		d.save = func(map[string]string) error { return nil }
	}
	if d.enumerate == nil {
		extra := cfg.Extra
		d.enumerate = func() ([]netip.Addr, error) {
			ifaces, err := interfaceAddrs()
			if err != nil {
				return nil, fmt.Errorf("list interfaces: %w", err)
			}
			hosts := enumerateHosts(ifaces, extra)
			if len(hosts) == 0 {
				return nil, errors.New("no usable network interfaces or scan ranges")
			}
			return hosts, nil
		}
	}
	return d
}

// AddKnown registers a device created from the stored endpoints.
func (d *Discovery) AddKnown(mac string, dev *TasmotaDevice) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.devices[mac] = dev
	d.health[mac] = &deviceHealth{}
}

// Devices is a snapshot of the devices to poll.
func (d *Discovery) Devices() []*TasmotaDevice {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]*TasmotaDevice, 0, len(d.devices))
	for _, dev := range d.devices {
		out = append(out, dev)
	}
	return out
}

// Running reports whether a sweep is running.
func (d *Discovery) Running() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.running
}

// LastError is the reason the last sweep could not run, or "".
func (d *Discovery) LastError() string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.lastErr
}

func (d *Discovery) changed() {
	if d.onChange != nil {
		d.onChange()
	}
}

// PollAll polls every known device once, tracks which ones are failing and
// requests a miss-triggered sweep if one is due.
func (d *Discovery) PollAll(ctx context.Context) {
	for _, dev := range d.Devices() {
		if ctx.Err() != nil {
			return
		}
		d.recordPoll(dev.mac, dev.PollStatus(ctx))
	}
	d.CheckLost(ctx)
}

// recordPoll notes whether a known device answered a poll.
func (d *Discovery) recordPoll(mac string, ok bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	h := d.health[mac]
	if h == nil {
		return
	}
	if ok {
		*h = deviceHealth{}
		return
	}
	if h.failSince.IsZero() {
		h.failSince = d.now()
	}
}

// CheckLost starts a sweep in the background if a known device is lost and the
// rate limit allows it. A request that the limit refuses is not remembered:
// the device stays lost, so the next poll round asks again and the sweep runs
// once the limit has passed. It reports whether a sweep was started.
func (d *Discovery) CheckLost(ctx context.Context) bool {
	d.mu.Lock()
	now := d.now()
	var lost []string
	for mac, h := range d.health {
		if !h.gaveUp && !h.failSince.IsZero() && now.Sub(h.failSince) >= lostAfter {
			lost = append(lost, mac)
		}
	}
	if len(lost) == 0 || d.running || (!d.lastStart.IsZero() && now.Sub(d.lastStart) < missSweepInterval) {
		d.mu.Unlock()
		return false
	}
	slices.Sort(lost)
	run := d.beginLocked(ctx, lost)
	d.mu.Unlock()

	d.log.Infof("%d device(s) lost, sweeping for them", len(lost))
	d.changed()
	d.spawn(func() { _ = d.run(run) })
	return true
}

// sweepRun is one running sweep.
type sweepRun struct {
	ctx    context.Context
	cancel context.CancelFunc
	lost   []string        // devices this miss-triggered sweep is looking for
	seen   map[string]bool // MACs that answered a probe
}

// beginLocked marks a sweep as running. The caller holds mu and has checked
// that none is running.
func (d *Discovery) beginLocked(ctx context.Context, lost []string) *sweepRun {
	sctx, cancel := context.WithCancel(ctx)
	d.running = true
	d.cancel = cancel
	d.lastStart = d.now()
	return &sweepRun{ctx: sctx, cancel: cancel, lost: lost, seen: make(map[string]bool)}
}

func (d *Discovery) begin(ctx context.Context) (*sweepRun, error) {
	d.mu.Lock()
	if d.running {
		d.mu.Unlock()
		return nil, errScanRunning
	}
	run := d.beginLocked(ctx, nil)
	d.mu.Unlock()
	d.changed()
	return run, nil
}

// Sweep runs a sweep and waits for it. It fails with errScanRunning if one is
// already running.
func (d *Discovery) Sweep(ctx context.Context) error {
	run, err := d.begin(ctx)
	if err != nil {
		return err
	}
	return d.run(run)
}

// StartSweep starts a sweep in the background, ignoring the miss-triggered
// rate limit. It fails with errScanRunning if one is already running.
func (d *Discovery) StartSweep(ctx context.Context) error {
	run, err := d.begin(ctx)
	if err != nil {
		return err
	}
	d.spawn(func() { _ = d.run(run) })
	return nil
}

// Cancel stops a running sweep; it does nothing if none is running.
func (d *Discovery) Cancel() {
	d.mu.Lock()
	cancel := d.cancel
	d.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// Run does a sweep at startup, then one every interval until ctx is done. A
// zero interval means startup only.
func (d *Discovery) Run(ctx context.Context, interval time.Duration) {
	if err := d.Sweep(ctx); err != nil && !errors.Is(err, errScanRunning) {
		d.log.Warnf("startup sweep: %s", err)
	}
	if interval <= 0 {
		return
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := d.Sweep(ctx); err != nil && !errors.Is(err, errScanRunning) {
				d.log.Warnf("periodic sweep: %s", err)
			}
		}
	}
}

type probeHit struct {
	ip     netip.Addr
	status *StatusResponse
}

// run does the sweep and ends it.
func (d *Discovery) run(r *sweepRun) error {
	defer r.cancel()
	start := d.now()
	hosts, err := d.sweep(r)

	d.mu.Lock()
	d.running = false
	d.cancel = nil
	cancelled := r.ctx.Err() != nil
	switch {
	case err != nil:
		d.lastErr = err.Error()
	case !cancelled:
		d.lastErr = ""
	}
	if err == nil && !cancelled {
		// A miss-triggered sweep that did not see a lost device counts
		// against it.
		for _, mac := range r.lost {
			h := d.health[mac]
			if h == nil || h.gaveUp || r.seen[mac] {
				continue
			}
			h.misses++
			if h.misses >= missSweepLimit {
				h.gaveUp = true
				d.log.Warnf("giving up looking for lost device %s after %d sweeps; only periodic or manual sweeps will find it", d.devices[mac].id, h.misses)
			}
		}
	}
	d.mu.Unlock()
	d.changed()

	switch {
	case err != nil:
		d.log.Warnf("sweep could not run: %s", err)
	case cancelled:
		d.log.Infof("sweep cancelled")
	default:
		d.log.Infof("sweep of %d host(s) found %d tasmota device(s) in %s", hosts, len(r.seen), d.now().Sub(start).Round(time.Millisecond))
	}
	return err
}

// sweep probes every host and merges what answers. It returns the number of
// hosts probed.
func (d *Discovery) sweep(r *sweepRun) (int, error) {
	hosts, err := d.enumerate()
	if err != nil {
		return 0, err
	}
	d.log.Infof("sweeping %d host(s)", len(hosts))

	jobs := make(chan netip.Addr)
	hits := make(chan probeHit)
	var wg sync.WaitGroup
	for range probeWorkers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for ip := range jobs {
				if r.ctx.Err() != nil {
					continue
				}
				status, err := d.probe(r.ctx, ip.String())
				if err != nil {
					d.log.Debugf("probe %s: %s", ip, err)
					continue
				}
				// Anything that parses as JSON but has no MAC is not a
				// Tasmota.
				if status == nil || status.ID() == "" {
					d.log.Debugf("probe %s: no MAC in response", ip)
					continue
				}
				hits <- probeHit{ip: ip, status: status}
			}
		}()
	}
	go func() {
		defer close(jobs)
		for _, ip := range hosts {
			select {
			case jobs <- ip:
			case <-r.ctx.Done():
				return
			}
		}
	}()
	go func() {
		wg.Wait()
		close(hits)
	}()

	for hit := range hits {
		r.seen[hit.status.ID()] = true
		d.merge(hit.ip.String(), hit.status)
	}
	return len(hosts), nil
}

// merge applies one probe result: a new device is added, a known one at a new
// IP is moved, a known one at the same IP is left alone.
func (d *Discovery) merge(ip string, status *StatusResponse) {
	mac := status.ID()
	var ev *DiscoveryEvent

	d.mu.Lock()
	known, found := d.endpoints[mac]
	switch {
	case !found:
		dev, err := d.newDevice(mac, ip)
		if err != nil {
			d.log.Errorf("found device %s at %s: %s", mac, ip, err)
			break
		}
		// Build it from the status in hand; it is not polled yet, so
		// nothing else touches it.
		dev.applyStatus(status)
		d.devices[mac] = dev
		d.endpoints[mac] = ip
		d.health[mac] = &deviceHealth{}
		d.saveLocked()
		d.log.Infof("found new device %s at %s (%s)", dev.id, ip, status.Name())
		ev = &DiscoveryEvent{DeviceID: dev.id, Name: status.Name(), Added: true}

	case known != ip:
		dev := d.devices[mac]
		if dev == nil {
			break
		}
		dev.SetIP(ip)
		d.endpoints[mac] = ip
		d.saveLocked()
		d.log.Infof("device %s moved from %s to %s", dev.id, known, ip)
		ev = &DiscoveryEvent{DeviceID: dev.id, Name: status.Name()}
	}
	d.mu.Unlock()

	if ev != nil && d.onDevice != nil {
		ev.Time = d.now()
		d.onDevice(*ev)
	}
}

// saveLocked persists the endpoints. The caller holds mu.
func (d *Discovery) saveLocked() {
	snapshot := make(map[string]string, len(d.endpoints))
	for mac, ip := range d.endpoints {
		snapshot[mac] = ip
	}
	if err := d.save(snapshot); err != nil {
		d.log.Errorf("failed to save endpoints: %s", err)
	}
}
