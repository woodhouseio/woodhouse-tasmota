package main

import (
	"encoding/json"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urfave/cli/v2"
)

// runApp runs the real flag set in-process and calls fn from the action.
func runApp(t *testing.T, args []string, fn func(c *cli.Context) error) {
	t.Helper()
	app := &cli.App{Flags: flags(), Action: fn}
	if err := app.Run(append([]string{"woodhouse-tasmota", "--store", "/tmp/unused"}, args...)); err != nil {
		t.Fatal(err)
	}
}

func TestSettingsPrecedence(t *testing.T) {
	const env = `{"devices":["192.0.2.10","192.0.2.11"],"scan_ranges":["192.0.2.0/24"],"scan_interval_hours":6,"debug":true}`
	envWant := Settings{
		Devices:           []string{"192.0.2.10", "192.0.2.11"},
		ScanRanges:        []string{"192.0.2.0/24"},
		ScanIntervalHours: 6,
		ScanInterval:      6 * time.Hour,
		Debug:             true,
	}
	tests := []struct {
		name string
		env  string
		args []string
		want Settings
	}{
		{"defaults", "", nil, Settings{ScanIntervalHours: 24, ScanInterval: 24 * time.Hour}},
		{"env", env, nil, envWant},
		{"absent interval keeps default", `{"debug":true}`, nil,
			Settings{ScanIntervalHours: 24, ScanInterval: 24 * time.Hour, Debug: true}},
		{"explicit 0 interval in env", `{"scan_interval_hours":0}`, nil,
			Settings{ScanIntervalHours: 0, ScanInterval: 0}},
		{"flag over env", env, []string{
			"--device", "192.0.2.20", "--scan-cidr", "198.51.100.0/24", "--scan-interval", "90m", "--debug=false"},
			Settings{
				Devices:           []string{"192.0.2.20"},
				ScanRanges:        []string{"198.51.100.0/24"},
				ScanIntervalHours: 6,
				ScanInterval:      90 * time.Minute,
			}},
		{"flag 0 interval over env", env, []string{"--scan-interval", "0"},
			Settings{
				Devices:           []string{"192.0.2.10", "192.0.2.11"},
				ScanRanges:        []string{"192.0.2.0/24"},
				ScanIntervalHours: 6,
				Debug:             true,
			}},
		{"flag only", "", []string{"--device", "192.0.2.20", "--device", "192.0.2.21", "-v"},
			Settings{
				Devices:           []string{"192.0.2.20", "192.0.2.21"},
				ScanIntervalHours: 24,
				ScanInterval:      24 * time.Hour,
				Debug:             true,
			}},
		{"partial flag keeps env for the rest", env, []string{"--debug=false"},
			Settings{
				Devices:           []string{"192.0.2.10", "192.0.2.11"},
				ScanRanges:        []string{"192.0.2.0/24"},
				ScanIntervalHours: 6,
				ScanInterval:      6 * time.Hour,
			}},
		{"max interval", `{"scan_interval_hours":8760}`, nil,
			Settings{ScanIntervalHours: 8760, ScanInterval: 8760 * time.Hour}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("WOODHOUSE_CLIENT_CONFIG", tt.env)
			runApp(t, tt.args, func(c *cli.Context) error {
				got, err := settings(c)
				if err != nil {
					t.Fatal(err)
				}
				if !reflect.DeepEqual(got, tt.want) {
					t.Errorf("got %+v, want %+v", got, tt.want)
				}
				return nil
			})
		})
	}
}

func TestSettingsInvalid(t *testing.T) {
	tests := []struct {
		name string
		env  string
		args []string
	}{
		{"wrong type in env", `{"debug":"yes"}`, nil},
		{"interval as string in env", `{"scan_interval_hours":"6"}`, nil},
		{"negative interval in env", `{"scan_interval_hours":-1}`, nil},
		{"interval too large in env", `{"scan_interval_hours":8761}`, nil},
		{"fractional interval in env", `{"scan_interval_hours":1.5}`, nil},
		{"negative interval flag", "", []string{"--scan-interval", "-1h"}},
		{"hostname device in env", `{"devices":["tasmota.example"]}`, nil},
		{"IPv6 device in env", `{"devices":["2001:db8::1"]}`, nil},
		{"mapped IPv6 device in env", `{"devices":["::ffff:192.0.2.1"]}`, nil},
		{"device with prefix in env", `{"devices":["192.0.2.1/32"]}`, nil},
		{"bad device flag", "", []string{"--device", "192.0.2.256"}},
		{"range too large in env", `{"scan_ranges":["10.0.0.0/16"]}`, nil},
		{"range /21 in env", `{"scan_ranges":["10.0.0.0/21"]}`, nil},
		{"IPv6 range in env", `{"scan_ranges":["2001:db8::/64"]}`, nil},
		{"not a range in env", `{"scan_ranges":["192.0.2.1"]}`, nil},
		{"range too large flag", "", []string{"--scan-cidr", "10.0.0.0/8"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("WOODHOUSE_CLIENT_CONFIG", tt.env)
			runApp(t, tt.args, func(c *cli.Context) error {
				if _, err := settings(c); err == nil {
					t.Error("want error")
				}
				return nil
			})
		})
	}
}

func TestSweepRanges(t *testing.T) {
	s := Settings{
		Devices:    []string{"192.0.2.10", "192.0.2.11"},
		ScanRanges: []string{"198.51.100.7/24"},
	}
	ranges, err := s.sweepRanges()
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, p := range ranges {
		got = append(got, p.String())
	}
	want := []string{"198.51.100.0/24", "192.0.2.10/32", "192.0.2.11/32"}
	if !slices.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
	hosts := enumerateHosts(nil, ranges)
	if len(hosts) != 254+2 {
		t.Errorf("got %d hosts, want 256", len(hosts))
	}
}

func TestClientConfig(t *testing.T) {
	clear := func(t *testing.T) {
		t.Setenv("WOODHOUSE_CORE_ADDR", "")
		t.Setenv("WOODHOUSE_CLIENT_ID", "")
		t.Setenv("WOODHOUSE_PAIR_TOKEN_FILE", "")
		t.Setenv("WOODHOUSE_PAIR_TOKEN", "")
	}

	t.Run("addr required", func(t *testing.T) {
		clear(t)
		runApp(t, nil, func(c *cli.Context) error {
			if _, err := clientConfig(c); err == nil {
				t.Error("want error without addr")
			}
			return nil
		})
	})
	t.Run("defaults", func(t *testing.T) {
		clear(t)
		runApp(t, []string{"--addr", "192.0.2.1:4000"}, func(c *cli.Context) error {
			cfg, err := clientConfig(c)
			if err != nil {
				t.Fatal(err)
			}
			if cfg.ServerAddr != "192.0.2.1:4000" || cfg.ClientID != "tasmota" || cfg.ClientVersion != version {
				t.Errorf("unexpected config %+v", cfg)
			}
			return nil
		})
	})
	t.Run("env", func(t *testing.T) {
		clear(t)
		t.Setenv("WOODHOUSE_CORE_ADDR", "unix:///run/woodhouse/core.sock")
		t.Setenv("WOODHOUSE_CLIENT_ID", "tasmota-env")
		t.Setenv("WOODHOUSE_PAIR_TOKEN_FILE", "/run/woodhouse/token")
		runApp(t, nil, func(c *cli.Context) error {
			cfg, err := clientConfig(c)
			if err != nil {
				t.Fatal(err)
			}
			if cfg.ServerAddr != "unix:///run/woodhouse/core.sock" || cfg.ClientID != "tasmota-env" || cfg.PairTokenFile != "/run/woodhouse/token" {
				t.Errorf("unexpected config %+v", cfg)
			}
			return nil
		})
	})
	t.Run("flag over env", func(t *testing.T) {
		clear(t)
		t.Setenv("WOODHOUSE_CORE_ADDR", "unix:///run/woodhouse/core.sock")
		t.Setenv("WOODHOUSE_CLIENT_ID", "tasmota-env")
		runApp(t, []string{"--addr", "192.0.2.1:4000", "--id", "flag-id"}, func(c *cli.Context) error {
			cfg, err := clientConfig(c)
			if err != nil {
				t.Fatal(err)
			}
			if cfg.ServerAddr != "192.0.2.1:4000" || cfg.ClientID != "flag-id" {
				t.Errorf("unexpected config %+v", cfg)
			}
			return nil
		})
	})
}

// jsonTags lists the JSON property names of a struct type, skipping "-".
func jsonTags(t reflect.Type) []string {
	var names []string
	for i := range t.NumField() {
		name, _, _ := strings.Cut(t.Field(i).Tag.Get("json"), ",")
		if name == "" || name == "-" {
			continue
		}
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

func TestClientManifest(t *testing.T) {
	raw, err := os.ReadFile("woodhouse-client.json")
	if err != nil {
		t.Fatal(err)
	}
	var m struct {
		ID           string `json:"id"`
		ConfigSchema struct {
			Properties map[string]json.RawMessage `json:"properties"`
		} `json:"config_schema"`
	}
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("woodhouse-client.json is not valid JSON: %v", err)
	}
	if m.ID != "woodhouse-tasmota" {
		t.Errorf("id is %q, want woodhouse-tasmota", m.ID)
	}
	var props []string
	for name := range m.ConfigSchema.Properties {
		props = append(props, name)
	}
	slices.Sort(props)
	if tags := jsonTags(reflect.TypeOf(Settings{})); !slices.Equal(props, tags) {
		t.Errorf("config_schema properties %v do not match Settings JSON tags %v", props, tags)
	}
}
