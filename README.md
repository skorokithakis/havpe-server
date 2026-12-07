# havpe-server

A standalone Go server that replaces Home Assistant as the voice pipeline
backend for the [Home Assistant Voice PE](https://www.home-assistant.io/voice-pe/)
device. It connects directly to each device over the ESPHome native API,
captures microphone audio, transcribes it with the selected STT provider
(ElevenLabs or Soniox), posts the transcript to a webhook (e.g. a chatbot), and
plays back the TTS response.


## Prerequisites

- Docker
- An ElevenLabs or Soniox API key for whichever speech providers you select
- A webhook URL that accepts a JSON POST and returns a response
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


## Configuration

| Variable             | Required | Description                                                                                    |
|----------------------|----------|------------------------------------------------------------------------------------------------|
| `STT_PROVIDER`       | No       | Speech-to-text provider: `elevenlabs` (default) or `soniox`.                                   |
| `TTS_PROVIDER`       | No       | Text-to-speech provider: `elevenlabs` (default) or `soniox`.                                   |
| `ELEVENLABS_API_KEY` | No       | Your ElevenLabs API key. Required only when `STT_PROVIDER` or `TTS_PROVIDER` is `elevenlabs`.  |
| `SONIOX_API_KEY`     | No       | Your Soniox API key. Required only when `STT_PROVIDER` or `TTS_PROVIDER` is `soniox`.          |
| `SONIOX_REGION`      | No       | Soniox cluster: `us` (default), `eu`, `jp`, or `in`. Must match the region of the Soniox project the key belongs to; an EU key only works with `eu`. |
| `SONIOX_VOICE`       | No       | Soniox TTS voice name. Defaults to `Sebastian`.                                                |
| `WEBHOOK_URL`        | Yes      | URL to POST transcripts to (receives JSON, returns JSON)                                       |
| `WEBHOOK_PAYLOAD`    | Yes      | JSON template for the POST body. `$transcript` is replaced with the JSON-escaped transcript and `$device` with the JSON-escaped name of the device that heard it. |
| `DEVICE_HOST`        | No       | Comma-separated list of Voice PE hostnames or IPs, for example `voice-kitchen.local,192.168.1.20`. If not set, the server discovers devices via mDNS. See [Multiple devices](#multiple-devices). |
| `API_PASSWORD`       | Yes      | Password for the shortcuts and settings CRUD APIs (HTTP Basic Auth).                           |
| `STT_LANGUAGE`       | No       | STT language code, used by both providers. Defaults to `en`.                                   |
| `TTS_SPEED`          | No       | TTS playback speed for both providers. Defaults to `1.0`. ElevenLabs accepts `0.7` to `1.2`, Soniox `0.7` to `1.3`. The server does not check the range: with an out-of-range value, every reply fails and the device plays the error tone. |

You can use a `.envrc` file with [direnv](https://direnv.net/) to set these
automatically.

### Multiple devices

The server connects to every device it knows about at the same time, and each
device runs its own pipeline: a wake word on one device does not affect the
others, and a device that goes offline is reconnected without interrupting
them. Shortcuts, settings and the webhook are shared by all devices.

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

### Speech providers

STT and TTS are selected independently, so you can mix providers. Both default
to ElevenLabs, which keeps an existing setup working without any new variables.
If either provider is Soniox, `SONIOX_API_KEY` is required; if either provider
is ElevenLabs, `ELEVENLABS_API_KEY` is still required. An unknown provider or
region stops the server at startup.

`SONIOX_REGION` must match the region that the Soniox project owning the key was
created in, because Soniox keys are scoped to one cluster. An EU project key
only works with `SONIOX_REGION=eu`.

With `TTS_PROVIDER=soniox`, the `stt_language` setting (from `STT_LANGUAGE` or
the settings file) is also used as the TTS language, so replies are spoken in
the same language that is transcribed.

To run both providers on Soniox:

```bash
docker run --network host \
  -e STT_PROVIDER=soniox \
  -e TTS_PROVIDER=soniox \
  -e SONIOX_API_KEY \
  -e SONIOX_REGION=eu \
  -e WEBHOOK_URL \
  -e WEBHOOK_PAYLOAD \
  -e API_PASSWORD \
  ghcr.io/skorokithakis/havpe-server
```


## Shortcuts

Shortcuts are an ordered list of regex/URL pairs that are checked against each
transcript before it is sent to the webhook. The first matching regex wins: the
server POSTs an empty body to the associated URL, plays the confirmation tone on
a 200 response, or plays the error sound on any other outcome. If no shortcut
matches, the transcript falls through to the normal webhook flow.

The shortcuts file is a JSON array of `["regex", "url"]` pairs:

```json
[
  ["turn on the lights", "http://homeassistant.local:8123/api/webhook/lights-on"],
  ["^(good night|goodnight)$", "http://homeassistant.local:8123/api/webhook/goodnight"]
]
```

Pass the path to this file with the `-shortcuts` flag. If the file does not
exist it is created automatically as an empty list (`[]`).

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


## Voice commands

These commands are handled by the server itself, before shortcuts and the webhook.
They change the volume of the device they were spoken to, and the device plays the
confirmation tone once the command is carried out, or the error sound when the
device has no media player, when it has not reported its volume yet (only for
the step commands), or when the level is above 100.

| Command | Effect |
|---------|--------|
| `volume up`, `louder` | Volume up by 10% |
| `volume down`, `quieter`, `softer` | Volume down by 10% |
| `volume N`, `set volume to N`, `set the volume to N` | Volume set to N%, where N is 0 to 100; `%` or `percent` may follow the number |
| `mute`, `unmute` | Mute and unmute |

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

For Docker, mount the settings file for persistence:

```bash
docker run --network host \
  -e ELEVENLABS_API_KEY \
  -e WEBHOOK_URL \
  -e WEBHOOK_PAYLOAD \
  -e API_PASSWORD \
  -v ./settings.json:/app/settings.json \
  ghcr.io/skorokithakis/havpe-server \
  -settings /app/settings.json
```


## Recording mode

Recording mode captures raw audio from the device and saves it as WAV files
for later use (e.g. as training data). In this mode the speech provider and
webhook environment variables are not required.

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

```bash
docker run --network host \
  -e ELEVENLABS_API_KEY \
  -e WEBHOOK_URL \
  -e WEBHOOK_PAYLOAD \
  -e API_PASSWORD \
  ghcr.io/skorokithakis/havpe-server
```

To use shortcuts, mount a file for persistence:

```bash
docker run --network host \
  -e ELEVENLABS_API_KEY \
  -e WEBHOOK_URL \
  -e WEBHOOK_PAYLOAD \
  -e API_PASSWORD \
  -v ./shortcuts.json:/app/shortcuts.json \
  ghcr.io/skorokithakis/havpe-server \
  -shortcuts /app/shortcuts.json
```

`--network host` is required so that mDNS discovery works and so the devices
can reach the HTTP server. If you want to skip discovery, set `DEVICE_HOST` to
the hostnames or IPs of your devices, comma separated:

```
-e DEVICE_HOST=voice-kitchen.local,192.168.1.20
```

### Docker Compose

The repository includes a `docker-compose.yml` that builds the image from the
checkout and keeps the shortcuts and settings files in a `config` volume. It
passes the variables above through from the environment, so set them in your
shell or in a `.env` file next to it, then run:

```bash
docker compose up -d --build
```

### From source

```bash
go build -o havpe-server . && ./havpe-server [-shortcuts shortcuts.json]
```

You need Go 1.25+ and must download `silero_vad.onnx` (the
[Silero VAD](https://github.com/snakers4/silero-vad) v5 ONNX model) and place
it in the working directory before running.

The server will:

1. Connect to each device on port 6053.
2. Start an HTTP server on port 8085 to serve audio files to the devices.
3. Subscribe to voice assistant events and handle the full pipeline.

Say the wake word, and the server will capture your speech, transcribe it,
send it to the webhook, and play the response back through the device you
spoke to.


## Running tests

```bash
go test ./...
```


## Webhook protocol

The server POSTs the body defined by `WEBHOOK_PAYLOAD` to `WEBHOOK_URL`. Before
sending, the literal string `$transcript` in the template is replaced with the
actual transcript, JSON-escaped so that embedded quotes, backslashes, newlines,
and other control characters do not break the JSON structure. The literal string
`$device` is replaced the same way with the name of the device that heard the
transcript, so one webhook can tell which device a request came from. Every
occurrence of each placeholder is replaced. A template without `$device` works
as before.

For example, with the default template:

```
WEBHOOK_PAYLOAD='{"message": "$transcript", "source": "havpe", "sender": "stavros"}'
```

a transcript of `Hello, world!` produces:

```json
{"message": "Hello, world!", "source": "havpe", "sender": "stavros"}
```

The webhook should return JSON with a `response` field:

```json
{"response": "The text to speak back."}
```

If the response is empty or missing, the server plays the confirmation tone
instead of TTS audio.

When there is a response, the server streams the synthesized audio to the
device from `http://<server>:8085/tts/<device-name>.mp3`, one URL per device
that holds that device's latest reply.

If the reply is a question, the device listens for an answer right after
playing it, without waiting for the wake word. The server checks whether the
reply ends with a question mark (`?`, `？` or `;`, the last of which covers
Greek text), ignoring trailing whitespace, quotes and brackets, and tells the
device to keep the conversation going. The answer is handled like any other
utterance. Replies that are not questions, questions whose audio could not be
synthesized, shortcut matches, empty replies and errors always end the
conversation.
