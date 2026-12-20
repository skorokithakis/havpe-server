# Project overview

havpe-server is a standalone Go server that replaces Home Assistant as the voice pipeline backend for Home Assistant Voice PE devices. It connects to one or more devices at once (from the comma-separated `DEVICE_HOST` list, or by repeated mDNS discovery), each in its own goroutine with its own VAD detector and pending TTS reply keyed by the device's ESPHome name, over the ESPHome native API (TCP port 6053, plaintext), subscribes to voice assistant events, and handles the full voice pipeline: when the device detects a wake word, the server captures the streamed PCM audio, runs local VAD (Silero, via ONNX) for endpoint detection, and streams audio in real time to Soniox for transcription via their WebSocket-based realtime STT API.

Once the transcript is ready, it is checked against configurable regex-based shortcuts (which fire webhook POSTs directly) or sent to the device's OpenAI-compatible Chat Completions backend, configured through the `-backends` JSON file. Backends with tools enabled can call catalogue-derived home-control function tools that send brain2 commands over Gweet via `HOME_COMMAND_URL`; the command catalogue is read once at startup from `HOME_COMMAND_CATALOGUE_URL` (default local brain2 `/api/commands`, userinfo rejected) and disables home commands when unavailable or `HOME_COMMAND_URL` is unset (without `HOME_COMMAND_URL`, shortcuts with a `command` query parameter are still blocked on save and execution while other webhooks work). Building door open is the only command accepted outside the catalogue (only while loaded), and printer off is never exposed. The reply text is synthesized back to speech via the Soniox TTS REST API and played on the device. The server also runs an HTTP server (port 8085) that serves audio files (tones, TTS responses) for the device to fetch, and exposes Basic Auth-protected CRUD APIs for shortcuts and settings. Configuration is done through environment variables (`SONIOX_API_KEY`, `SONIOX_REGION`, `SONIOX_VOICE`, `HOME_COMMAND_URL`, `HOME_COMMAND_CATALOGUE_URL`, `SYMPHONY_BASE_URL`, `SYMPHONY_API_TOKEN`, `ANTHROPIC_API_KEY`, `ANTHROPIC_MODEL`, `ANTHROPIC_BASE_URL`, `TZ`, `DEVICE_HOST`, `API_PASSWORD`) and CLI flags (`-shortcuts`, `-backends`, `-record-dir`, `-settings`). The entire server is a single Go binary, with the bulk of the logic in `main.go`.

# Releasing

To release a new Docker image on GHCR, tag the commit with a semver tag and push:

```
git tag v0.X.Y && git push origin master v0.X.Y
```

The GitHub Actions workflow builds and pushes `ghcr.io/skorokithakis/havpe-server` with the version tag and `latest`.
