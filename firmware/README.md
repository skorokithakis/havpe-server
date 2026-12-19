# Voice PE firmware for Live sessions

`firmware/voice-pe-live.yaml` builds the official Home Assistant Voice PE
firmware with the ESPHome changes needed for interruptible Gemini Live audio:

- `firmware/voice-pe-live.yaml` is a pinned copy of
  `esphome/home-assistant-voice-pe@f42a7c87649e3d151063489fc2c11298406386a1`
  `home-assistant-voice.factory.yaml` (including its BLE/serial provisioning
  and update support), with its include pointed at `voice-pe-base.yaml`.
- `firmware/voice-pe-base.yaml` is the matching pinned copy of
  `home-assistant-voice.yaml` at the same commit, with these changes:
  - `esphome.min_version: 2027.1.0-dev`, because `voice_assistant.live_session`
    needs ESPHome PR #24348
    (`esphome/esphome@b689362283fbb4e5da54e775843cc66839b56f60`); ESPHome
    2026.12.1 does not have the PR and cannot build this configuration.
  - `api.encryption` removed so `havpe-server` can use the plaintext native API
    on port 6053.
  - `voice_assistant.live_session: true`, enabling concurrent microphone
    streaming during media-player playback and WAV decode support.
  - `voice_kit` pinned to the same `f42a7c8...` Voice PE commit instead of
    `dev`.
  - The local `stop` wake word model is armed on `voice_assistant.on_start`
    when `id(va).is_live_session()` is true, and disarmed on `on_end` and
    `on_client_disconnected` (without disturbing a ringing timer). Normal wake
    words still follow the original path and send their wake phrase in
    `VoiceAssistantRequest`; the stop model never starts a conversation,
    including a late detection just as a session becomes idle.
  - A `Live Session` LED effect and phase script animate the ring with a slow
    breathing pulse in the ring's configured colour from `on_start` until the
    phase resets on `on_end`, `on_client_disconnected` or `on_error`. The server
    sends no per-turn events during Live, so one calm look covers the whole
    session instead of the normal listening/thinking/replying animations.
    `on_end` resets the phase after the one-second error pulse only if it is
    still the error phase, so a Live session started in that second keeps it.

## Personal overlay

`firmware/stavros.yaml` includes `firmware/voice-pe-live.yaml` as a package
and applies the device owner's customisations on top: fixed Wi-Fi credentials,
the two custom `stavrobot` and `stop` wake word models, and removal of the
stock wake words, VAD, and wake word sensitivity select.

It needs a local `firmware/secrets.yaml` (gitignored) defining `wifi_ssid` and
`wifi_password`:

```bash
/tmp/esphome-live/bin/esphome config firmware/stavros.yaml
/tmp/esphome-live/bin/esphome compile firmware/stavros.yaml
```

The compiled images are written under
`firmware/.esphome/build/home-assistant-voice/build/` as with the base
configuration.

## Plaintext API and OTA warning

This firmware deliberately disables ESPHome API encryption and
authentication (`api: encryption` removed). Traffic on port 6053, including
microphone audio and media controls, is unencrypted. Anyone who can reach the
device on the network can listen to the microphone, control the media player,
reboot the device and start OTA updates.

Native ESPHome OTA is a separate listener on TCP port 3232 (the default for
`ota: platform: esphome`). This configuration sets no OTA `password:`, so
uploads on port 3232 are unauthenticated as well: anyone who can reach port
3232 can flash the device. (`ota: platform: http_request` is the update-pull
path used by the `update` entity, not another listening port.) Because there
is no OTA password, firewall/network isolation is required:

- Run the device only on a trusted private LAN or isolated IoT VLAN.
- Block TCP 6053 (API), TCP 3232 (OTA), and the `havpe-server` HTTP ports from
  untrusted networks; never expose port 6053 or port 3232 to the internet.
- If port 3232 cannot be isolated, add a password to the `ota: platform:
  esphome` block in a local copy, for example `password: !secret ota_password`,
   then build and upload with that local configuration. The
  API on port 6053 remains plaintext and still requires isolation.

Provisioning does not silently add encryption. `esp32_ble`/`improv_ble` and
`improv_serial` only provision Wi-Fi credentials; they do not add an API
encryption key. After provisioning, confirm the resolved configuration still
has no `encryption:` under `api:` and no OTA password unless you added one:

```bash
/tmp/esphome-live/bin/esphome config firmware/voice-pe-live.yaml | grep -A15 '^api:'
```

The `api:` block must show `id`, `on_client_connected`, `on_client_disconnected`
and `port: 6053`, with no `encryption:` line. The generated configuration
compiles plaintext API support (`USE_API_PLAINTEXT`) without `USE_API_NOISE`,
so provisioning cannot turn API encryption on; only a YAML change adding
`api: encryption:` can. Do not adopt or re-flash the device with a
dashboard-generated YAML that adds `api: encryption:`; keep using these files,
or delete the encryption block again, so `havpe-server` can connect.

## Building

Use Python 3.12–3.15. The ESPHome version must be the pinned PR commit, not a
release:

```bash
python3 -m venv /tmp/esphome-live
/tmp/esphome-live/bin/pip install \
  "git+https://github.com/esphome/esphome.git@b689362283fbb4e5da54e775843cc66839b56f60"
/tmp/esphome-live/bin/esphome config firmware/voice-pe-live.yaml
/tmp/esphome-live/bin/esphome compile firmware/voice-pe-live.yaml
```

ESPHome keeps its data directory next to the configuration file, in
`firmware/.esphome/`, not in the current working directory. From the repository
root the compiled firmware is therefore written under
`firmware/.esphome/build/home-assistant-voice/build/`:

- `firmware.factory.bin` — complete image (bootloader, partition table and
  application) for flashing at offset `0x0` over USB serial.
- `firmware.ota.bin` — application image used for OTA updates.
- `home-assistant-voice.bin` — raw application image.

When running ESPHome from inside `firmware/`, the same files are under
`.esphome/build/home-assistant-voice/build/`.

The configuration was validated and fully compiled in an isolated temporary
directory with ESPHome `2027.1.0-dev` at commit
`b689362283fbb4e5da54e775843cc66839b56f60` (factory and OTA images were
produced); ESPHome `2026.12.1` is rejected through `esphome.min_version`.

## Flashing

No flashing is done by the repository. Choose the method that matches the
device's current state.

### USB serial flashing or recovery

Use this for the first flash or when over-the-air flashing is unavailable.

1. Put the Voice PE in bootloader mode: disconnect it from power, press and
   hold the center button, connect a USB-C data cable to the computer, keep
   holding briefly, then release. There is no LED or sound indication; a new
   serial port appears on the computer (for example `/dev/ttyACM0` or
   `/dev/ttyUSB0` on Linux, or a `COM` port on Windows).
2. Flash the factory image with the pinned ESPHome CLI, replacing the port if
   needed:

   ```bash
   /tmp/esphome-live/bin/esphome upload firmware/voice-pe-live.yaml --device /dev/ttyACM0
   ```

   `esphome upload` selects `firmware.factory.bin` from the configuration's
   build directory for a serial target and writes it at offset `0x0`. If the
   port is not writable, grant the user serial-port access (on Linux, add the
   user to the `dialout` group and log out and back in), or use the manual
   command:

   ```bash
   /tmp/esphome-live/bin/python -m esptool --chip esp32s3 --port /dev/ttyACM0 \
     --baud 460800 write-flash 0x0 \
     firmware/.esphome/build/home-assistant-voice/build/firmware.factory.bin
   ```

3. Disconnect and reconnect USB power. Provision Wi-Fi through Improv
   (ESPHome/Home Assistant) or flash a local copy with a `wifi:` block.

### OTA update of a running device

If you can reach the device's ESPHome update port, use the command below.
OTA uses a separate port and follows the running firmware's OTA authentication
settings, which can reference the API key. If the running firmware requires an
update password, set it in your local YAML configuration before uploading.

```bash
/tmp/esphome-live/bin/esphome upload firmware/voice-pe-live.yaml --device <host-or-ip>
```

Use `esphome run` instead of `upload` to build, upload and follow logs.
Use `--ota-password` or `ESPHOME_OTA_PASSWORD` only for a prebuilt image
without a YAML file. If you do not know the password, use USB serial.

### Recovery to official firmware

If the custom firmware does not boot or cannot be reached:

1. Enter bootloader mode as described above.
2. Open the official Voice PE web installer at
   <https://firmware.nabucasa.com/install/voice-pe/> in Chrome or Edge, select
   the serial port that appeared, and install the official Nabu Casa
   firmware. Reinstalling from bootloader erases device data, including
   stored Wi-Fi provisioning, so provision the device again afterwards.
3. Alternatively, flash the built `firmware.factory.bin` again with the USB
   serial command above if the image is known good.

## Provisioning and device variant

The copied factory configuration includes `esp32_ble`/`improv_ble` and serial
Improv, so no Wi-Fi credentials are stored in the repository. Provision the
device with ESPHome or Home Assistant after flashing. If you prefer fixed
Wi-Fi credentials, add a `wifi:` block with `ssid:`/`password:` to a local copy
of `firmware/voice-pe-base.yaml`.

These files target the 16 MB Voice PE factory image. For the 8 MB flash
variant, start from the pinned official `home-assistant-voice.8mb.yaml` at
commit `f42a7c87649e3d151063489fc2c11298406386a1` and carry over the same
changes from `firmware/voice-pe-base.yaml` (`min_version: 2027.1.0-dev`,
removed `api.encryption`, `voice_assistant.live_session: true`, pinned
`voice_kit` source, and the Live stop-word logic).
