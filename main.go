package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/jimjibone/log"
	"github.com/jimjibone/wh/v2/bridges"
	"github.com/jimjibone/wh/v2/clients"
	"github.com/jimjibone/wh/v2/shared/stores"
	"github.com/urfave/cli/v2"
)

type JsonNumber float64

func (js *JsonNumber) UnmarshalJSON(p []byte) error {
	// Try to unmarshal as number.
	var num float64
	if err := json.Unmarshal(p, &num); err == nil {
		*js = JsonNumber(num)
		return nil
	}

	// Try to unmarshal as string.
	var s string
	if err := json.Unmarshal(p, &s); err == nil {
		n, err := strconv.ParseFloat(s, 64)
		if err != nil {
			return err
		}
		*js = JsonNumber(n)
		return nil
	}

	return fmt.Errorf("invalid float value: %s", p)
}

type StatusResponse struct {
	Status struct {
		Module       int
		DeviceName   string
		FriendlyName []string
		Topic        string
		ButtonTopic  string
		Power        JsonNumber
		PowerLock    JsonNumber
		PowerOnState int
		LedState     int
		LedMask      string
		SaveData     int
		SaveState    int
		SwitchTopic  string
		SwitchMode   []int
		ButtonRetain int
		SwitchRetain int
		SensorRetain int
		PowerRetain  int
		InfoRetain   int
		StateRetain  int
	}
	StatusNET struct {
		Hostname   string
		IPAddress  string
		Gateway    string
		Subnetmask string
		DNSServer  string
		Mac        string
		Webserver  int
		WifiConfig int
		WifiPower  float64
	}

	// StatusSTS has the same shape as a Tasmota STATE message (POWER, POWER1,
	// POWER2, ...). StatusSNS has the same shape as a SENSOR message (ENERGY,
	// ESP32, ...). Both are absent on devices that do not report them.
	StatusSTS json.RawMessage
	StatusSNS json.RawMessage
}

func (sr *StatusResponse) Name() string {
	name := sr.Status.Topic
	if len(sr.Status.FriendlyName) > 0 {
		name = sr.Status.FriendlyName[0]
	}
	return name
}

func (sr *StatusResponse) ID() string {
	id := sr.StatusNET.Mac
	id = strings.ToLower(strings.Join(strings.Split(id, ":"), ""))
	return id
}

func (sr *StatusResponse) String() string {
	power, _ := ParsePower(sr.StatusSTS)
	channels := make([]string, 0, len(power))
	for _, ch := range sortedChannels(power) {
		state := "off"
		if power[ch] {
			state = "on"
		}
		channels = append(channels, fmt.Sprintf("%d=%s", ch, state))
	}
	return fmt.Sprintf("id: %q, name: %q, mac: %s, power: [%s]", sr.ID(), sr.Name(), sr.StatusNET.Mac, strings.Join(channels, " "))
}

func GetCommand(ctx context.Context, endpoint, command string, debug bool) ([]byte, error) {
	url := fmt.Sprintf("http://%s/cm?cmnd=%s", endpoint, command)
	if debug {
		log.Debugf("GET %s", url)
	}

	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return nil, err
	}

	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()

	req = req.WithContext(ctx)

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	return io.ReadAll(resp.Body)
}

func GetStatus(ctx context.Context, endpoint string, debug bool) (*StatusResponse, error) {
	resp, err := GetCommand(ctx, endpoint, `Status%200`, debug)
	if err != nil {
		return nil, err
	}

	if debug {
		log.Debugf("status response: %s", resp)
	}

	status := &StatusResponse{}
	err = json.Unmarshal(resp, status)
	if err != nil {
		return nil, err
	}

	return status, nil
}

// version is set at build time: -ldflags "-X main.version=1.2.3".
var version = "dev"

const (
	// defaultClientID is the bridge ID used when neither --id nor
	// WOODHOUSE_CLIENT_ID is set. Existing installs use it: do not change it.
	defaultClientID = "tasmota"

	defaultScanIntervalHours = 24
	maxScanIntervalHours     = 8760 // one year
)

// Settings are the user-configurable options, matching config_schema in
// woodhouse-client.json. An installed bridge gets them as JSON in
// WOODHOUSE_CLIENT_CONFIG; a command-line flag that is set wins over it.
type Settings struct {
	// Devices are addresses probed on every sweep, as /32 ranges.
	Devices []string `json:"devices"`
	// ScanRanges are extra IPv4 ranges to sweep (/22 or smaller).
	ScanRanges []string `json:"scan_ranges"`
	// ScanIntervalHours is the time between periodic sweeps; 0 disables them.
	ScanIntervalHours int  `json:"scan_interval_hours"`
	Debug             bool `json:"debug"`

	// ScanInterval is the effective sweep interval: ScanIntervalHours, or
	// --scan-interval when that is set. It is not a setting.
	ScanInterval time.Duration `json:"-"`
}

// settings resolves the settings: built-in defaults, then
// WOODHOUSE_CLIENT_CONFIG, then flags that were set explicitly.
func settings(c *cli.Context) (Settings, error) {
	// Decoding into a pre-filled struct keeps the default for an absent key
	// and takes an explicit 0.
	s := Settings{ScanIntervalHours: defaultScanIntervalHours}
	if _, err := clients.DecodeEnvConfig(&s); err != nil {
		return Settings{}, err
	}
	if c.IsSet("device") {
		s.Devices = c.StringSlice("device")
	}
	if c.IsSet("scan-cidr") {
		s.ScanRanges = c.StringSlice("scan-cidr")
	}
	s.ScanInterval = time.Duration(s.ScanIntervalHours) * time.Hour
	if c.IsSet("scan-interval") {
		s.ScanInterval = c.Duration("scan-interval")
		if s.ScanInterval < 0 {
			return Settings{}, errors.New("--scan-interval must not be negative")
		}
	} else if s.ScanIntervalHours < 0 || s.ScanIntervalHours > maxScanIntervalHours {
		return Settings{}, fmt.Errorf("scan_interval_hours %d must be between 0 and %d", s.ScanIntervalHours, maxScanIntervalHours)
	}
	if c.IsSet("debug") {
		s.Debug = c.Bool("debug")
	}
	if _, err := s.sweepRanges(); err != nil {
		return Settings{}, err
	}
	return s, nil
}

// sweepRanges returns the extra ranges for discovery: the scan ranges, then
// each device address as a /32.
func (s Settings) sweepRanges() ([]netip.Prefix, error) {
	ranges, err := ParseScanCIDRs(s.ScanRanges)
	if err != nil {
		return nil, err
	}
	for _, d := range s.Devices {
		addr, err := netip.ParseAddr(d)
		if err != nil || !addr.Is4() {
			return nil, fmt.Errorf("device %q is not an IPv4 address", d)
		}
		ranges = append(ranges, netip.PrefixFrom(addr, 32))
	}
	return ranges, nil
}

// clientConfig builds the client config from flags, then the installer's
// environment variables. Store is left for the caller.
func clientConfig(c *cli.Context) (clients.ClientConfig, error) {
	cfg := clients.ClientConfig{
		ServerAddr:        c.String("addr"),
		ClientID:          c.String("id"),
		ClientName:        "Tasmota Bridge",
		ClientDescription: "Bridge for Tasmota devices",
		ClientVersion:     version,
	}
	clients.FromEnv(&cfg)
	if cfg.ServerAddr == "" {
		return cfg, errors.New("--addr or WOODHOUSE_CORE_ADDR is required")
	}
	if cfg.ClientID == "" {
		cfg.ClientID = defaultClientID
	}
	return cfg, nil
}

// setLogLevel sets the log level from the debug setting.
func setLogLevel(debug bool) {
	if debug {
		log.SetOptions(log.WithMinLevel(log.DebugLevel))
	} else {
		log.SetOptions(log.WithMinLevel(log.InfoLevel))
	}
}

// flags returns the command-line flags. Defaults are applied in settings and
// clientConfig so that they cannot override the environment.
func flags() []cli.Flag {
	return []cli.Flag{
		&cli.PathFlag{
			Name:     "store",
			Usage:    "path to config storage location",
			Required: true,
		},
		&cli.StringFlag{
			Name:  "addr",
			Usage: "woodhouse-core server address (host:port or unix:///path); default $WOODHOUSE_CORE_ADDR",
		},
		&cli.StringFlag{
			Name:  "id",
			Usage: "ID used by this bridge; default $WOODHOUSE_CLIENT_ID, else \"tasmota\"",
		},
		&cli.StringSliceFlag{
			Name:  "device",
			Usage: "device IPv4 address to probe on every sweep (repeatable)",
		},
		&cli.StringSliceFlag{
			Name:  "scan-cidr",
			Usage: "extra IPv4 range to sweep for devices, e.g. 192.0.2.0/24 (repeatable; /22 or smaller)",
		},
		&cli.DurationFlag{
			Name:  "scan-interval",
			Usage: "how often to sweep the network for new or moved devices (default 24h; 0 = only at startup, on request and when a device is lost)",
		},
		&cli.BoolFlag{
			Name:    "debug",
			Aliases: []string{"v"},
			Usage:   "enable debug logging",
		},
	}
}

func main() {
	app := &cli.App{
		Name:  "woodhouse-tasmota",
		Usage: "Woodhouse client for Tasmota devices.",
		Flags: flags(),
		Commands: []*cli.Command{
			{
				Name:      "add-device",
				Usage:     "Add a Tasmota device by its IP",
				ArgsUsage: "<device-ip-1> <device-ip-2...>",
				Action: func(args *cli.Context) error {
					// Create the store.
					store := stores.NewFSStore(args.String("store"))

					// Load previous endpoints.
					endpoints := make(map[string]string) // key=id (mac), value=ip
					if store.Has("endpoints") {
						err := stores.GetJson(store, "endpoints", &endpoints)
						if err != nil {
							return fmt.Errorf("failed to get previous endpoints: %w", err)
						}
					}

					// Parse remaining args for the device IP address.
					ips := args.Args().Slice()
					if len(ips) == 0 {
						return fmt.Errorf("no IP address provided")
					}
					for _, rawIP := range ips {
						// Check that this is a valid IP.
						ip := net.ParseIP(rawIP)
						if ip == nil {
							return fmt.Errorf("invalid IP address %q", rawIP)
						}
						ipString := ip.String()
						log.Infof("connecting to %s", ipString)

						// Check that we can connect to this IP.
						status, err := GetStatus(context.Background(), ipString, true)
						if err != nil {
							return err
						}
						log.Infof("status: %v", status)

						// Add the IP to the list if it's new.
						endpoints[status.ID()] = ipString
					}

					// Save the new endpoints.
					err := stores.SetJson(store, "endpoints", endpoints)
					if err != nil {
						return err
					}

					return nil
				},
			},
		},
		Before: func(args *cli.Context) error {
			// Setup logging from the flag; the action sets it again once
			// the settings are resolved.
			setLogLevel(args.Bool("debug"))
			return nil
		},
		Action: func(args *cli.Context) error {
			// Check the settings before anything starts.
			set, err := settings(args)
			if err != nil {
				return err
			}
			cfg, err := clientConfig(args)
			if err != nil {
				return err
			}
			setLogLevel(set.Debug)
			scanRanges, err := set.sweepRanges()
			if err != nil {
				return err
			}

			// Create the store.
			store := stores.NewFSStore(args.String("store"))

			// Load previous endpoints.
			endpoints := make(map[string]string) // key=id (mac), value=ip
			if store.Has("endpoints") {
				err := stores.GetJson(store, "endpoints", &endpoints)
				if err != nil {
					return fmt.Errorf("failed to get previous endpoints: %w", err)
				}
			}

			// Create the client.
			cfg.Store = store
			client := bridges.NewBridge(bridges.BridgeConfig{ClientConfig: cfg})

			// SIGINT and SIGTERM cancel ctx, which stops the polls, the
			// sweeps and the client. As PID 1 in a container an unhandled
			// SIGTERM would be ignored.
			wg := &sync.WaitGroup{}
			defer wg.Wait()
			ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
			defer stop()

			// Discovery owns the device set. Sweeps and the poll loop run
			// concurrently, so the set is only touched through it.
			disc := NewDiscovery(DiscoveryConfig{
				Endpoints: endpoints,
				Save:      func(m map[string]string) error { return stores.SetJson(store, "endpoints", m) },
				NewDevice: func(mac, ip string) (*TasmotaDevice, error) { return NewTasmotaDevice(client, mac, ip) },
				Extra:     scanRanges,
			})

			// Set up known devices.
			for mac, ip := range endpoints {
				// Each offline device takes a second to poll.
				if ctx.Err() != nil {
					return nil
				}
				dev, err := NewTasmotaDevice(client, mac, ip)
				if err != nil {
					return err
				}
				ok := dev.PollStatus(ctx)
				disc.AddKnown(mac, dev)
				disc.recordPoll(mac, ok)
			}

			// The bridge device starts sweeps on request.
			bridgeDev := NewBridgeDevice(ctx, disc)
			if err := client.AddDevice(bridgeDev.Device()); err != nil {
				return fmt.Errorf("failed to add bridge device: %w", err)
			}

			// Start the Tasmota goroutine.
			wg.Add(1)
			go func() {
				defer wg.Done()
				ticker := time.NewTicker(2 * time.Second)
				defer ticker.Stop()
				for {
					select {
					case <-ctx.Done():
						return

					case <-ticker.C:
						disc.PollAll(ctx)
					}
				}
			}()

			// Sweep at startup (in the background so startup is not
			// blocked), then periodically.
			wg.Add(1)
			go func() {
				defer wg.Done()
				disc.Run(ctx, set.ScanInterval)
			}()

			go func() {
				<-ctx.Done()
				client.Stop()
			}()

			log.Infof("woodhouse-tasmota %s starting", version)

			// Run the client.
			if err := client.Run(); err != nil {
				return err
			}

			return nil
		},
	}

	err := app.Run(os.Args)
	if err != nil {
		log.Fatalln(err)
	}
}
