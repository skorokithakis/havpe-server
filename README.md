# havpe-server

A standalone Go server that replaces Home Assistant as the voice pipeline
backend for the [Home Assistant Voice PE](https://www.home-assistant.io/voice-pe/)
device. It connects directly to each device over the ESPHome native API,
captures microphone audio, transcribes it with Soniox, sends the transcript to
an OpenAI-compatible chat completions backend (optionally with home-control
tools), and plays back the reply with Soniox TTS.


## Prerequisites

- Docker
- A Soniox API key, unless every device uses a Gemini Live backend
- An API key for the chat backend, for example OpenAI, or a Google AI Studio key for Gemini Live
- One or more Voice PE devices on the same network, reachable on port 6053


## Preparing the Voice PE firmware

The server uses the ESPHome native API in **plaintext mode** (no encryption,
no authentication). If the device's firmware has an `encryption:` block under
the `api:` section, you need to remove it. Open
`home-assistant-voice.yaml` (in the repository root) and make sure the `api:`
section looks like this:

```yaml
api:
  id: api_id
  on_client_connected:
    - script.execute: control_leds
  on_client_disconnected:
    - script.execute: control_leds
```

If there is an `encryption:` block with a `key:` underneath it, delete both
lines. Then re-flash the firmware to the device.

Gemini Live devices also need the live-capable Voice PE firmware, built from
`firmware/voice-pe-live.yaml`; see [firmware/README.md](firmware/README.md) for
the pinned ESPHome version and build steps. The server rejects a device mapped
to a Live backend if its firmware does not advertise the live-session feature
flag (256) and logs a clear error explaining that the live-capable firmware is
required.


## Configuration

| Variable             | Required | Description                                                                                    |
|----------------------|----------|------------------------------------------------------------------------------------------------|
| `SONIOX_API_KEY`     | Yes*     | Your Soniox API key. Not required in recording mode, or when every configured device backend uses Gemini Live. |
| `SONIOX_REGION`      | No       | Soniox cluster: `us` (default), `eu`, `jp`, or `in`. Must match the region of the Soniox project the key belongs to; an EU key only works with `eu`. |
| `SONIOX_VOICE`       | No       | Soniox TTS voice name. Defaults to `Sebastian`.                                                |
| `HOME_COMMAND_URL`   | No       | Secret URL for home tool commands, POSTed as `?command=<command>` to brain2 through Gweet. Read independently of backend tools so stored home shortcuts are recognised and validated. If unset, startup continues with home commands disabled and shortcuts with a `command` query parameter are refused on save and execution; other webhooks still work. |
| `HOME_COMMAND_CATALOGUE_URL` | No | Read-only brain2 command catalogue URL, fetched once at startup without authentication. Defaults to `http://127.0.0.1:27535/api/commands`; URLs with userinfo are rejected. Restart to refresh. If unavailable, malformed, inconsistent or empty, home commands are disabled with a logged warning. |
| `SYMPHONY_BASE_URL`  | No       | Symphony daemon base URL for the Live ticket tools. Both this and `SYMPHONY_API_TOKEN` are needed to offer them. |
| `SYMPHONY_API_TOKEN` | No       | Symphony API token for the Live ticket tools. Secret; only whether it is set is shown on the status page. |
| `ANTHROPIC_API_KEY`  | No       | Anthropic API key for the Live `ask_claude` tool. Secret; only whether it is set is shown on the status page. |
| `ANTHROPIC_MODEL`    | No       | Claude model for `ask_claude`. Defaults to `claude-opus-5-5`. |
| `ANTHROPIC_BASE_URL` | No       | Anthropic API base URL for `ask_claude`. Defaults to `https://api.anthropic.com`. |
| `TZ`                 | No       | Server time zone used by the Live `get_current_time` tool. |
| `DEVICE_HOST`        | No       | Comma-separated list of Voice PE hostnames or IPs, for example `voice-kitchen.local,192.168.1.20`. If not set, the server discovers devices via mDNS. See [Multiple devices](#multiple-devices). |
| `API_PASSWORD`       | Yes      | Password for the shortcuts and settings CRUD APIs and the status dashboard (HTTP Basic Auth).  |
| `STT_LANGUAGE`       | No       | STT and TTS language code. Defaults to `en`.                                                   |
| `TTS_SPEED`          | No       | TTS playback speed. Defaults to `1.0`; Soniox accepts `0.7` to `1.3`. The server does not check the range: with an out-of-range value, every reply fails and the device plays the error tone. |

*Outside recording mode.

Backend API keys are either written in the backends file (`api_key`) or named
there with `api_key_env`; set any variables named that way as well. You can use
a `.envrc` file with [direnv](https://direnv.net/) to set these automatically.

### Multiple devices

The server connects to every device it knows about at the same time, and each
device runs its own pipeline: a wake word on one device does not affect the
others, and a device that goes offline is reconnected without interrupting
them. Each device uses the backend mapped to its ESPHome name in the backends
file and keeps its own conversation history. Shortcuts and settings are shared
by all devices.

There are two ways to tell the server which devices to use:

- **`DEVICE_HOST` set:** the server connects to each listed host and keeps
  reconnecting to each one on its own, with a delay that grows up to 60 seconds
  between failed attempts.
- **`DEVICE_HOST` not set:** the server browses mDNS about every 35 seconds
  for ESPHome devices whose hostname starts with `home-assistant-voice-`, and
  connects to each one it finds that it is not already connected to. A device
  that goes offline is reconnected by the next browse that finds it, at
  whichever address it then has. A browse that finds nothing is not an error;
  the server keeps looking.

Each device is known by its ESPHome name, the `name` in the device's ESPHome
configuration. Two connected devices must not share a name: the server refuses
the connection of the second one and retries later.

### Soniox

Soniox is used for both speech-to-text and text-to-speech for non-Live devices.
`SONIOX_API_KEY` is required outside recording mode unless every device uses a
Gemini Live backend. `SONIOX_REGION` must match the region that the Soniox
project owning the key was created in, because Soniox keys are scoped to one
cluster. An EU project key only works with `SONIOX_REGION=eu`. An unknown
region stops the server at startup.

The `stt_language` setting (from `STT_LANGUAGE` or the settings file) is also
used as the TTS language, so replies are spoken in the same language that is
transcribed.

The Soniox realtime STT config includes a home-automation context derived
from the loaded brain2 command catalogue: the domain, available rooms and
device terms, and a description of the available voice commands. When the
catalogue is unavailable it only mentions the speaker-volume command.

### Chat backends

Outside recording mode, `-backends` must point to a JSON file describing the
chat backends. See [backends.example.json](backends.example.json) for a
ready-to-edit example: OpenAI as the default with tools enabled, and a
Stavrobot placeholder backend mapped to the device `kitchen`. Every backend's
key must be set at startup, so delete the placeholder backend and device entry if you do not use
them.

```json
{
  "default": "openai",
  "devices": {
    "kitchen": "stavrobot"
  },
  "backends": {
    "openai": {
      "base_url": "https://api.openai.com/v1",
      "api_key_env": "OPENAI_API_KEY",
      "model": "gpt-6-luna",
      "system_prompt": "You are a home voice assistant. Reply very briefly in plain text without markdown, and answer in the user's language.",
      "tools": true
    },
    "stavrobot": {
      "base_url": "https://chat.example.com/v1",
      "api_key_env": "STAVROBOT_API_KEY",
      "model": "stavrobot",
      "tools": false
    }
  }
}
```

- `default` is required and names the backend used by devices not listed in
  `devices`.
- `devices` is optional and maps an ESPHome device name to a backend name.
  The name is the `name` in the device's ESPHome configuration. The server logs
  it for each device when it connects, in a line like
  `HelloResponse: server_info="..." name="kitchen" api_version=1.10`.
- `backends` maps each backend name to its config. `base_url` and `model` are
  required, plus exactly one of `api_key` (the key itself) and `api_key_env`
  (the name of an environment variable that holds the key). `system_prompt`,
  `system_prompt_file` and `tools` are optional; use at most one of
  `system_prompt` and `system_prompt_file`. `system_prompt_file` names a file
  containing the system prompt, resolved relative to the directory containing
  the backends file unless the path is absolute. Prompt files are read once at
  startup for both Chat Completions and Live backends: restart the server to
  pick up edits. `voice` is optional and only allowed on backends with
  `"live": true`, where it sets the Gemini Live voice name (for example
  `Kore`); leave it unset to use Gemini's default voice. Prefer `api_key_env`
  if the file may be shared or committed.
- Requests are POSTed to `{base_url}/chat/completions` (a trailing slash on
  `base_url` is fine) with `Authorization: Bearer <key>`. The server fails at
  startup if the file is missing or invalid, a required field is missing, both
  `system_prompt` and `system_prompt_file` are set, a prompt file is unreadable,
  both or neither of `api_key` and `api_key_env` are set, or a referenced key
  variable is empty.
- A backend with `"live": true` uses Gemini Live through Google AI Studio
  instead of Chat Completions. `model` is the Live model (for example
  `gemini-3.8-live`), `base_url` is optional and defaults to Google's
  `BidiGenerateContent` WebSocket endpoint, and exactly one of `api_key` and
  `api_key_env` is required. Live devices do not use Soniox, transcript
  shortcuts, or conversation history across wake sessions. With `tools`
  enabled they get the catalogue-derived home tools, `end_conversation`, and the Live-only
  tools described under [Gemini Live](#gemini-live) independently; the text
  `reply` and shortcut editing tools are not exposed. A session ends on
  explicit stop, on `end_conversation`, or after 5 seconds without speech or
  playback. A Live-only configuration does not require `SONIOX_API_KEY`;
  mixed Live and Chat Completions configurations still do.

### Gemini Live

Live sessions are enabled per device by mapping the device to a backend with
`"live": true`:

```json
{
  "default": "openai",
  "devices": {
    "kitchen": "gemini-live"
  },
  "backends": {
    "openai": {
      "base_url": "https://api.openai.com/v1",
      "api_key_env": "OPENAI_API_KEY",
      "model": "gpt-4.1-mini",
      "tools": true
    },
    "gemini-live": {
      "live": true,
      "api_key_env": "GEMINI_API_KEY",
      "model": "gemini-3.8-live",
      "system_prompt": "You are a home voice assistant. Reply very briefly, and answer in the user's language.",
      "tools": true,
      "voice": "Kore"
    }
  }
}
```

A Live wake word starts one Gemini Live session with the session's `RUN_START`
event carrying `live=1` and a unique, single-use `url`. The device streams 16 kHz
mono PCM (preferring the second microphone channel, `data2`, when present) while
a paced continuous 24 kHz mono WAV stream plays on its media player. The WAV
includes silence between turns, keeps a small bounded lead and never catches up
with a burst after a slow read. When Gemini interrupts, queued audio and the
partially consumed current chunk are dropped without ending the WAV stream.

The session ends on explicit device stop, on the model's `end_conversation`
tool, after 5 seconds without speech or playback, or on a Gemini error. Server
end sends `RUN_END` and closes the WAV stream; a failed or disconnected playback
fetch, or a URL that is never fetched (20 second timeout), also ends the session
and removes the URL. Only local wake words start Live sessions; announcements
and Home Assistant started conversations are not used. Old single-use URLs
return 404 and a replaced session cannot send a stale `RUN_END`.

When a Live backend has `tools` enabled, it also gets `get_current_time`
(server local date, time and time zone using `TZ`), `ask_claude` when
`ANTHROPIC_API_KEY` is set (`ANTHROPIC_MODEL` defaults to `claude-opus-5-5`,
`ANTHROPIC_BASE_URL` to `https://api.anthropic.com`), and the six Symphony
ticket tools (`symphony_list_tickets`, `symphony_read_ticket`,
`symphony_create_ticket`, `symphony_add_comment`, `symphony_ticket_action`,
`symphony_list_projects`) when both `SYMPHONY_BASE_URL` and `SYMPHONY_API_TOKEN`
are set. `symphony_ticket_action` can mark a ticket done, park it, or start a
Draft ticket, and the model treats the user's "open tickets" as state Needs
Input. Before creating or commenting on a ticket, or starting one, the model is
told to read the details back and wait for a spoken yes; the device speaker is
shared, so treat that confirmation as convenience rather than authentication.

#### Hardware checks and recovery

1. Build and flash the live-capable firmware using
   [firmware/README.md](firmware/README.md), configure the device name in
   `devices`, and start the server. The connection log's
   `DeviceInfoResponse` line should show `voice_assistant_feature_flags` with
   bit 256 set.
2. Say the local wake word and confirm the spoken reply starts streaming. While
   it speaks, interrupt it by speaking again; queued speech should stop promptly
   and the model should answer the new speech. If `tools` is enabled, ask it to
   turn a light on or off and confirm the home command runs.
3. Say "stop" or "hang up" (or trigger the device's stop path) and confirm the
   microphone closes and the reply audio stops. Repeat with a wake followed by
   silence: the session should end after 5 seconds without speech or playback.
4. Disconnect or stop the server while a session is playing. The device should
   return to idle after the media player finishes or times out; restart the
   server and confirm the device reconnects. If a session is stuck, say the
   stop wake word or restart the server; the device reconnects with backoff or
   mDNS discovery. Re-flash the official firmware if you need to return the
   device to non-Live operation.

Each device keeps its own conversation history. A request sends the system
prompt (if set), the history, and the new user message; the assistant reply is
appended. Tool calls and results are kept in the history too. History is kept
for 5 minutes after the last turn, so separate wake words share context for a
while, and is cleared when the device disconnects. Shortcuts, volume commands,
errors and failed backend requests do not change the history. Provider-specific
fields (`extra_content`, where Gemini 3 and 4 put their thought signatures) are
preserved when the assistant message is sent back.

### Home tools

When a backend has `"tools": true`, it also gets `reply(text, wait_for_answer)`,
which ends the turn: `text` is spoken and `wait_for_answer` says whether to keep
listening for the answer without another wake word. Set `wait_for_answer` to
`true` when the reply asks the user something or expects an answer. The server
does not send `tool_choice`, because Anthropic models with extended thinking
reject a forced tool call. If the model returns plain text instead of calling
`reply`, the server speaks that text and ends the conversation. Use this instead of the
question-mark follow-up rule, which applies only to backends with `tools`
disabled.

When a backend has `"tools": true`, home tools are derived from the brain2
catalogue returned by `HOME_COMMAND_CATALOGUE_URL` (a read-only GET without
authentication, default `http://127.0.0.1:27535/api/commands`). The catalogue URL
must not include userinfo. The catalogue is read once at startup: restart the
server to pick up brain2 configuration changes. A failed, malformed,
inconsistent or empty catalogue logs a warning and leaves the server running
with all home controls disabled: no home tools, no home shortcut sends and no
building-door tool. A missing `HOME_COMMAND_URL` also disables home commands
without stopping startup and blocks shortcut URLs carrying a `command` query
parameter while leaving other webhooks working. Disabled forms are not offered,
and the model can only call controls present in the catalogue.

| Tool | Arguments | brain2 command |
|------|-----------|----------------|
| `set_lights` | `room`: available rooms, `all` when all lights are available, or `living room ceiling`; `state`: `on`, `off` | `<room> light <state>`, `all lights <state>`, or `living room ceiling <state>` |
| `set_light_brightness` | `room`: available dimmable rooms or `living room ceiling`; `percent`: integer from the catalogue range | `<room> light brightness <percent>` or `living room ceiling brightness <percent>` |
| `set_light_color` | `room`: available colour rooms or `living room ceiling`; `color`: 6 hex digits | `<room> light color <color>` or `living room ceiling color <color>` |
| `set_device` | `action`: advertised device action, e.g. `christmas tree on`, `tv off`, `printer on`, `vacuum start` | the chosen action |
| `set_automation` | `room`: available automation rooms or `all` when global automation is available; `state`: `on`, `off` | `<room> automation <state>` or `automation <state>` |
| `wake_computer` | none | `computer wake` |
| `open_building_door` | none | `building door open` |

In the light tools, `living room` controls the small lamp and `living room
ceiling` is a separate control. `open_building_door` is the only command offered
outside the brain2 catalogue, and only while the catalogue is available.
Printer off is deliberately never offered or accepted: brain2 requires two off
commands within 15 seconds to shut the printer down. The removed bedroom
projector is not exposed.

A tool call POSTs the command to `HOME_COMMAND_URL` as the query parameter
`command` (query-escaped), with an empty body. Gweet is one-way: a 2xx response
only means the command was sent, not that it has run. Tool results tell the
model exactly that, and report `failed` with a reason otherwise. Invalid tool
arguments are also returned as failed results so the model can recover.

Commands must match the catalogue forms (or the building-door exception), so
the model cannot invent rooms, devices or actions. The server stops a request
after a small fixed limit of model calls in one tool loop and plays the error
sound instead of looping forever.

### Shortcut tools

When `-shortcuts` is set, backends with `"tools": true` also receive four
shortcut tools:

- `list_shortcuts()` returns every shortcut as `{index, regex, command}` for
  home shortcuts, or `{index, regex, custom: true}` for other shortcuts. It
  never returns a URL.
- `create_shortcut(regex, command)` appends a home shortcut.
- `update_shortcut(index, regex, command)` replaces an existing home shortcut.
- `delete_shortcut(index)` removes an existing home shortcut.

A home shortcut points at `HOME_COMMAND_URL` with a single `command` query
parameter; the model only sees the regex and that command, never any shortcut
URL. Shortcut URLs are matched to `HOME_COMMAND_URL` after normalising host and
scheme case, default ports and percent-encodings of unreserved path characters
(for example `/%68ook` matches `/hook` without rewriting stored URLs); the rest
of the path and authentication must match exactly so routing differences such as
`/hook` versus `/hook/` are preserved. Redirect destinations get the same home
command query validation, while unrelated redirects keep following up to the
ten-redirect limit. Regexes must start with `^` and end with `$` and match
case-insensitively. Transcripts often end with punctuation, so allow it, for
example `^movie time\W*$`.

Commands may use regex capture placeholders (`$1`, `${1}`, `${name}`; `$$`
for a literal `$`) filled from the transcript when the shortcut matches. Use
`${1}` when text follows a placeholder directly, otherwise it is read as part
of the group name or number. For example, regex `^office (\d+) percent\W*$`
with command `office lights brightness ${1}` sends `office lights brightness
5` for `office 5 percent`. `list_shortcuts` shows the template as the command.
A command without placeholders must be a command the loaded brain2 catalogue
supports (standard forms and allowed legacy equivalents) or `building door
open`; a command with placeholders is accepted if every placeholder refers to
a group the regex defines, and the expanded command is validated against the
catalogue when the shortcut matches. Printer off, projector, unknown commands
and disabled forms are rejected. When the catalogue is unavailable, creating,
updating or sending home shortcuts fails without POSTing; custom webhooks are
unaffected. An invalid expanded command does not send anything and plays the
error sound.

Indexes come from `list_shortcuts`. Invalid regexes or commands, out-of-range
indexes, and attempts to update or delete a custom shortcut return a `failed:`
tool result without writing anything.


## Shortcuts

Shortcuts are an ordered list of regex/URL pairs that are checked against each
transcript before it is sent to the chat backend. The first matching regex
wins: the server POSTs an empty body to the associated URL, plays the
confirmation tone on a 200 response, or plays the error sound on any other
outcome. If no shortcut matches, the transcript falls through to the chat
backend.

The shortcuts file is a JSON array of `["regex", "url"]` pairs:

```json
[
  ["turn on the lights", "http://homeassistant.local:8123/api/webhook/lights-on"]
]
```

Pass the path to this file with the `-shortcuts` flag. If the file does not
exist it is created automatically as an empty list (`[]`).

Existing shortcuts are not migrated automatically when upgrading. Remove any
remaining goodnight shortcut manually: both an old custom goodnight webhook and
a home-command shortcut whose command is `goodnight` (which is now rejected
without sending). Leave unrelated custom webhooks unchanged.

### Capture placeholders

For custom shortcuts, each query parameter value in the shortcut URL is
URL-decoded, expanded as a Go `regexp.Expand` template against the transcript's
submatches, and URL-encoded again before the POST. The path, host, and query
parameter names are left untouched. Expansion supports `$1`, `${1}`, `${name}`
for named groups, and `$$` for a literal `$`. Use `${1}` when text follows a
placeholder directly: for capture `5`, `${1}0` expands to `50`, whereas `$10`
refers to group 10. The braces stop the group name or number from being
extended by the following characters.

For example, with the shortcut

```json
["^office (\\d+) percent\\W*$", "http://homeassistant.local:8123/api/webhook/office?percent=$1"]
```

the transcript `office 50 percent` POSTs to the URL with `percent=50`. A home
shortcut command can be templated the same way: `office lights brightness
${1}` becomes `office lights brightness 50`. Home shortcuts expand only the
`command` value and leave `HOME_COMMAND_URL`'s own query unchanged. Because
the command is URL-encoded in the shortcuts file, `$` appears as `%24` there;
decoding before expansion handles it.

Expanded values are re-encoded, so captures containing spaces or query
characters cannot inject extra parameters. Home shortcut commands accept
standard forms and allowed legacy equivalents, including the legacy living
room ceiling and lamp targets. Expanded home commands are validated against
the loaded catalogue at match time (plus `building door open` while the
catalogue is available); printer off, projector, unsupported commands and
unavailable catalogues never POST and the server plays the error sound.
Custom shortcuts pointing at the `HOME_COMMAND_URL` endpoint also have any
`command` query values validated, even with extra parameters, duplicates or a
fragment, so they cannot bypass the restriction. With no `HOME_COMMAND_URL`,
shortcuts with any `command` query parameter are refused at save and execution,
including expanded templates; webhooks without that query parameter still work.

### Shortcuts CRUD API

When `-shortcuts` is set, the server exposes a small REST API on the same port
(8085) for managing shortcuts at runtime. All endpoints require HTTP Basic Auth
with any username and `API_PASSWORD` as the password.

| Method   | Path                  | Description                                      |
|----------|-----------------------|--------------------------------------------------|
| `GET`    | `/shortcuts`          | Return the full list as a JSON array             |
| `POST`   | `/shortcuts`          | Append a new `["regex", "url"]` pair             |
| `PUT`    | `/shortcuts/{index}`  | Replace the shortcut at the given index          |
| `DELETE` | `/shortcuts/{index}`  | Remove the shortcut at the given index           |

Changes are persisted to the shortcuts file immediately after each write.
On `POST` and `PUT`, a shortcut URL that targets the normalised
`HOME_COMMAND_URL` endpoint has every `command` query value validated against
the loaded catalogue; templates use the same placeholder-group check as the
model shortcut tools and are fully validated again when expanded at match time.
When `HOME_COMMAND_URL` is unset, `POST` and `PUT` reject shortcuts whose URL
has a `command` query parameter, while other webhook URLs remain allowed.


## Voice commands

These commands are handled by the server itself, before shortcuts and the chat
backend. They change the volume of the device they were spoken to, and the
device plays the confirmation tone once the command is carried out, or the
error sound when the device has no media player, when it has not reported its
volume yet (only for the step commands), or when the level is above 11.

| Command | Effect |
|---------|--------|
| `volume up`, `louder` | Volume up by 1/11 |
| `volume down`, `quieter`, `softer` | Volume down by 1/11 |
| `volume N`, `set volume to N`, `set the volume to N` | Volume set to N/11, where N is 0 to 11; percentages such as `5%` or `5 percent` are not accepted |

## Settings

Runtime settings (currently `stt_language` and `tts_speed`) can be adjusted
without restarting the server. They are stored in a JSON file specified by the
`-settings` flag (default: `settings.json`).

Precedence: settings file > environment variables > built-in defaults.

The server exposes a REST API on port 8085 for reading and updating settings at
runtime. All endpoints require HTTP Basic Auth with any username and
`API_PASSWORD` as the password.

| Method | Path        | Description                                      |
|--------|-------------|--------------------------------------------------|
| `GET`  | `/settings` | Return current settings as a JSON object         |
| `PUT`  | `/settings` | Update settings; accepts a partial JSON object   |

```bash
# Read current settings
curl -u :yourpassword http://localhost:8085/settings

# Update TTS speed
curl -u :yourpassword -X PUT -H 'Content-Type: application/json' \
  -d '{"tts_speed": 1.25}' http://localhost:8085/settings
```

Changes are persisted to the settings file immediately after each write.

For Docker, mount the settings and backends files for persistence:

```bash
docker run --network host \
  -e SONIOX_API_KEY \
  -e OPENAI_API_KEY \
  -e HOME_COMMAND_URL \
  -e API_PASSWORD \
  -v ./settings.json:/app/settings.json \
  -v ./backends.json:/app/backends.json:ro \
  ghcr.io/skorokithakis/havpe-server \
  -settings /app/settings.json \
  -backends /app/backends.json
```


### Status dashboard

A read-only HTML status page is served at `GET /` on port 8085, behind the
same HTTP Basic Auth as `/settings` (any username and `API_PASSWORD`). It
refreshes every 10 seconds and shows the configured services (Soniox, home
tools, Symphony tools, Claude, clock, shortcuts, recording mode, device
discovery), the chat backends and which devices use them, every device seen
since the process started (connected or disconnected, with its address,
backend, connection and last wake times), and totals since start for wake
words, shortcut matches, chat requests, tool calls, TTS replies and errors. Only
whether a secret is set and the name of its environment variable are shown; key
values, passwords and the `HOME_COMMAND_URL` value are never rendered. The
counters are in memory only and reset when the server restarts.


## Recording mode

Recording mode captures raw audio from the device and saves it as WAV files
for later use (e.g. as training data). In this mode the Soniox and chat
backend configuration are not required.

```bash
docker run --network host \
  -e API_PASSWORD \
  -v ./recordings:/app/recordings \
  ghcr.io/skorokithakis/havpe-server \
  -record-dir /app/recordings
```

Each wake-word trigger produces a single WAV file containing the full session
audio. The session ends automatically after 5 seconds of silence. Files are
numbered sequentially across sessions (`001.wav`, `002.wav`, ...).

**Note:** You should add `micro_wake_word.stop:` to `on_start` and
`micro_wake_word.start:` to `on_end` in your ESPHome YAML to prevent the
wake word model from falsely triggering during recording and killing the
session. Also ensure `silence_detection: false` is set on the
`voice_assistant.start` action.

### Segmenting recordings

The `segment.py` script splits a session WAV into individual utterances using
Silero VAD. It requires [uv](https://docs.astral.sh/uv/) (dependencies are
installed automatically on first run).

```bash
./segment.py recording.wav output_dir/
```

Files are numbered sequentially (`001.wav`, `002.wav`, ...). If the output
directory already contains numbered files, numbering continues from the
highest existing number. Use `--padding-ms` to control how much silence to
keep around each segment (default: 200ms).


## Running

### Docker

Copy `backends.example.json` to `backends.json`, delete the placeholder
Stavrobot backend and device entry if you do not use them, and set the
`api_key_env` variable for every backend you keep. With OpenAI as the default
with tools enabled:

```bash
docker run --network host \
  -e SONIOX_API_KEY \
  -e OPENAI_API_KEY \
  -e HOME_COMMAND_URL \
  -e API_PASSWORD \
  -v ./backends.json:/app/backends.json:ro \
  ghcr.io/skorokithakis/havpe-server \
  -backends /app/backends.json
```

To use shortcuts, mount a file for persistence as well:

```bash
docker run --network host \
  -e SONIOX_API_KEY \
  -e OPENAI_API_KEY \
  -e HOME_COMMAND_URL \
  -e API_PASSWORD \
  -v ./shortcuts.json:/app/shortcuts.json \
  -v ./backends.json:/app/backends.json:ro \
  ghcr.io/skorokithakis/havpe-server \
  -shortcuts /app/shortcuts.json \
  -backends /app/backends.json
```

`--network host` is required so that mDNS discovery works and so the devices
can reach the HTTP server. If you want to skip discovery, set `DEVICE_HOST` to
the hostnames or IPs of your devices, comma separated:

```
-e DEVICE_HOST=voice-kitchen.local,192.168.1.20
```

### Docker Compose

The repository includes a `docker-compose.yml` that builds the image from the
checkout and keeps the shortcuts, settings and backends files in a `config`
volume mounted at `/config`. Copy `backends.example.json` to `backends.json`,
delete the placeholder Stavrobot backend and device entry if you do not use
them, and set every remaining backend's `api_key_env` variable plus the other
variables above in your shell or in a `.env` file next to it. Then copy the
file into the volume and start the server:

```bash
cp backends.example.json backends.json
docker compose create --build
docker compose cp backends.json main:/config/backends.json
docker compose up -d
```

If a backend uses `system_prompt_file`, keep the private prompt file alongside
`backends.json` in the `config` volume rather than in the repository, and
reference it by a relative path (for example
`"system_prompt_file": "system-prompt.txt"`):

```bash
docker compose cp system-prompt.txt main:/config/system-prompt.txt
```

Run that copy before `docker compose up -d`, and restart the container after
changing the prompt file.

### From source

```bash
go build -o havpe-server . && ./havpe-server -shortcuts shortcuts.json -backends backends.json
```

You need Go 1.25+ and must download `silero_vad.onnx` (the
[Silero VAD](https://github.com/snakers4/silero-vad) v5 ONNX model) and place
it in the working directory before running.

The server will:

1. Connect to each device on port 6053.
2. Start an HTTP server on port 8085 to serve audio files to the devices.
3. Subscribe to voice assistant events and handle the full pipeline.

Say the wake word, and the server will capture your speech, transcribe it,
get a reply, and play the response back through the device you spoke to.


## Running tests

```bash
go test ./...
```


## QA dashboard

To run the dashboard without real devices or API keys, after cloning run:

```bash
.symphony/setup
.symphony/serve
```

`setup` downloads ONNX Runtime and the Silero VAD model and builds the server.
`serve` starts it in recording mode. Open http://localhost:8085/ and use the
password `qa-password`.


## Replies and follow-ups

When there is a reply, the server streams the synthesized audio to the
device from `http://<server>:8085/tts/<device-name>.mp3`, one URL per device
that holds that device's latest reply.

For backends with `tools` enabled, the model indicates a follow-up by calling
`reply(text, wait_for_answer)` with `wait_for_answer` set to `true`; the device
then listens for an answer right after playing the spoken text, without waiting
for the wake word. For backends with
`tools` disabled, the server instead checks whether the reply ends with a
question mark (`?`, `？` or `;`, the last of which covers Greek text), ignoring
trailing whitespace, quotes and brackets. The answer is handled like any other
utterance and is added to the device's conversation history. Replies that do not
ask for a follow-up, or whose audio could not be synthesized, end the device's
follow-up listening; history still lasts for the 5 minute timeout.
