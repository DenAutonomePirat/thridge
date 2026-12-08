# Theta–Slack bridge

A small Go service that crossposts new posts between one Theta group and the
Slack channel `#theta`. It uses Slack Socket Mode, so it does not need a public
HTTP endpoint.

## Requirements

- Go 1.22+
- A Slack app installed in the workspace with Socket Mode enabled
- A Theta account that can create posts in the target group

The Slack app needs an app-level token with `connections:write`, and these bot
scopes:

- `chat:write`
- `channels:read` and `channels:history` for a public channel, or
  `groups:read` and `groups:history` for a private channel

Subscribe the app to the `message.channels` event for a public channel, or
`message.groups` for a private channel. Invite the bot to `#theta`.

## Run

Set the following environment variables in WSL:

```sh
export SLACK_BOT_TOKEN=xoxb-...
export SLACK_APP_TOKEN=xapp-...
export THETA_BEARER_TOKEN=...
export THETA_GROUP_REF=your-theta-group-slug
go run .
```

Optional settings:

- `THETA_API_URL` (defaults to `https://api.theta.dk/v1`)
- `POLL_INTERVAL` (defaults to `15s`, minimum `1s`)
- `STATE_FILE` (defaults to `bridge-state.json`)

On its first run, the bridge records the latest Theta posts as a baseline
without sending them to Slack. New Theta posts are polled; new Slack messages
are sent to Theta. The state file tracks already-forwarded messages and should
be kept between restarts.

Messages are marked with their source to prevent crossposting loops. This is a
simple text bridge: attachments, reactions, edits, and threaded replies are
not mirrored.

## Run with Docker Compose

Copy the example environment file and replace the placeholder values with your
tokens and Theta group slug:

```sh
cp .env.example .env
```

Build the image and start the bridge:

```sh
docker compose up --build -d
docker compose logs -f thridge
```

Compose builds `thridge:local` from the included Dockerfile, pulling its base
images if needed. Bridge state is kept in the named `thride-state` volume
across container restarts. Stop the service with `docker compose down`.
The real `.env` file is ignored by Git; do not commit it.
