# woodhouse-tasmota

A Woodhouse bridge for [Tasmota](https://tasmota.github.io/docs/)-flashed devices. It polls each
configured device over its HTTP API (`Status 0`) and exposes it to Woodhouse, forwarding on/off
and toggle actions back to the device.

## Device shape (schema v2)

Device IDs are `tasmota<mac>` (lowercase, no separators). The `endpoints` file in the store is
still keyed by bare MAC.

- Root endpoint `0`: `info` and `online`. `device_temperature` when the device reports an ESP32
  internal temperature. There is no `update` or `identify`: the bridge cannot do either.
- One endpoint per power channel (`POWER` or `POWER1..N`), ID `1`..`N`, labelled from the
  device's FriendlyName for that channel, else `Output N`. Each has `on_off` with `toggle`.
- `power_meter` from the `ENERGY` sensor object, with only the attributes the device reports
  (voltage, current, power, energy in kWh). One meter on a single-channel device sits on endpoint
  `1`; one meter on a multi-channel device measures the whole device and sits on the root
  endpoint; several meters (array values) map to channels in order.

The endpoints and services are built from the first successful status poll, so a device that is
offline when the bridge starts appears once it first answers. Restart the bridge after changing
the device's channels or sensors.

## Usage

Run the bridge:

```sh
woodhouse-tasmota --store <path> --addr <woodhouse-server-addr>
```

Devices are found automatically (see below) and remembered in the store, so they are polled again
after a restart.

`add-device` is the fallback for networks the sweep can't reach (other VLANs, ranges larger than
/22, ...). It adds devices by IP, with the bridge stopped:

```sh
woodhouse-tasmota --store <path> add-device <device-ip-1> [<device-ip-2> ...]
```

## Discovery

The bridge finds devices by sweeping the network: it sends the `Status 0` HTTP command (1 second
timeout, 32 hosts at a time) to every host in
each up, non-loopback IPv4 interface network, and to any `--scan-cidr` range. A host counts as a
Tasmota device only if it answers with JSON that includes a MAC address; anything else (refused,
timeout, a web password, other JSON) is skipped silently. An interface network larger than /24 is
cut down to the /24 around the interface address. The bridge's own addresses and each network's
network and broadcast addresses are skipped.

Devices are matched by MAC address:

- Unknown MAC: the device is added and saved to the store.
- Known MAC at a different IP: the device is updated to the new IP ("moved from X to Y") and the
  store is saved. This follows DHCP changes.
- Known MAC at the same IP: nothing happens.

A sweep runs:

- once in the background at startup;
- every `--scan-interval` (default 24h; `0` disables periodic sweeps);
- on request, from the bridge device (below), ignoring the limit that follows;
- when a known device has failed polls for 60 seconds and counts as lost. Miss-triggered sweeps
  start at most one per hour, counting a sweep of any kind: a request inside that window is
  deferred until the hour has passed, if the device is still lost. After 3 miss-triggered sweeps
  that did not find a device answering, the bridge logs a warning and stops sweeping for that
  device; periodic and requested sweeps still find it. The count resets when the device answers a
  poll again.

Only one sweep runs at a time.

Flags:

- `--scan-cidr` - extra IPv4 range to sweep, e.g. `192.0.2.0/24`. Repeatable. A range larger than
  /22 or an IPv6 range is an error at startup.
- `--scan-interval` - time between periodic sweeps (default `24h`, `0` to disable).

## Bridge device

The bridge adds a `BRIDGE` device, `tasmotabridge` ("Tasmota Bridge"), with a `pairing` service
(no timed window, no code entry):

- `start` starts a sweep in the background and returns at once; it fails with "scan already
  running" if one is running.
- `stop` cancels a running sweep.
- `state` is `busy` while any sweep runs, else `idle`.
- `last_error` is set if a sweep could not run at all (for example no usable interfaces) and
  cleared by the next sweep that runs.
- `recent` lists the devices the sweeps added or found at a new IP, newest first, up to 10 and up
  to 24 hours old. It is kept in memory only.
- The `paired` event is emitted for each newly added device (not for one that only moved).

Key flags:

- `--store` (required) — path to local storage for pairing/config state and the known device list
- `--addr` (required) — Woodhouse server address
- `--id` — bridge ID (default `tasmota`)
- `--scan-cidr`, `--scan-interval` - see Discovery
- `--debug` / `-v` — enable debug logging

## Taskfile tasks

- `task build` — build the bridge binary into `build-<os>-<arch>/`
- `task run` — build and run the bridge (extra args after `--` are passed through)
- `task init-deploy` — create/populate `.env` with the deploy variables (`DEPLOY_HOST`,
  `DEPLOY_USER`, `DEPLOY_DIR`, `DEPLOY_GOOS`, `DEPLOY_GOARCH`)
- `task deploy` — build for the configured deploy target, rsync it to the remote host, and
  restart its systemd service

`build-component` and `build-and-deploy-component` are internal helpers shared by the tasks
above; they aren't meant to be run directly.
