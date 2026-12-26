# matrix-cantibeam

A [Matrix](https://matrix.org) bridge for the chat of a [Cantibeam](https://cantibeam.com) Portal. Your Cantibeam
chats show up as rooms on your own Matrix server, and what you write in those rooms goes back to the chat.

It is a personal ("puppeting") bridge: every Matrix user signs in with their own portal account, and sees exactly the
chats that account has. It is built on the [mautrix-go](https://github.com/mautrix/go) bridge framework, but it is not
a project of the mautrix organisation.

## What it does

| | Cantibeam to Matrix | Matrix to Cantibeam |
|---|---|---|
| Text messages | yes | yes |
| Shared files, with their caption | yes | yes |
| Deleting a message | yes | yes |
| Read state | yes | yes |
| Group name | yes | yes, for group admins |
| Members joining and leaving, names, profile photos | yes | no |
| Starting a chat with one member | yes | yes (`start-chat`) |
| Groups | existing ones appear | creating one: no, use the portal or the app |

The Cantibeam chat has no replies, edits, reactions or typing notices, so the bridge has none either.

Good to know:

- The portal cannot push, so the bridge asks for news every few seconds (`poll_interval`, 5 by default).
- A message deleted on the portal disappears from the room at once in a busy chat, and within five minutes in a quiet
  one. The portal only tells about deletions for fifteen minutes: one that happens while the bridge is down for
  longer stays in the room.
- The portal throws shared files away after a while. The copy in the Matrix room stays.
- People you blocked in Cantibeam are left out of group rooms, as in the app.

## Security: read this once

Cantibeam chats are end-to-end encrypted. **That encryption ends at the bridge.** The bridge decrypts your messages
and hands them to your Matrix server, which stores them like any other Matrix message. Only bridge to a Matrix server
you trust with these chats. You can turn on Matrix's own encryption between the bridge and your devices (see
[Matrix encryption](#matrix-encryption)), but the bridge itself always sees the text.

To do its work the bridge keeps two things per signed-in user in its database (`/data/matrix-cantibeam.db`):

- the token of its link with the portal. The portal limits this token to the chat: it cannot read schedules, songs or
  anything else;
- your chat key, opened with your chat password. The password itself is not kept, and the message you typed it in is
  removed from the room.

So treat the data folder as a secret. To take the bridge's access away, send `logout` to the bridge bot, or choose
*Unlink* next to the bridge under *Linked apps* on the portal's *Organisation* page.

## What you need

- A Matrix server where you can add an application service: Synapse, Dendrite, Conduit, continuwuity and the like.
  You need to be able to edit its configuration.
- Docker on the machine that runs the bridge. That machine and the Matrix server must be able to reach each other.
- A Cantibeam Portal that knows chat bridges (the version that added *Chat bridge* to *Linked apps*), reachable from
  the bridge, and an account on it with a chat password set.

## Installation with Docker

Everything the bridge keeps lives in one folder that you map to `/data`: its configuration, the registration file for
your Matrix server, its database and its log. The container sets itself up in three starts.

### 1. First start: write the configuration

Pick a folder for the data and start the container once. The settings below save you most of the editing; they are
only read on this very first start.

```sh
mkdir -p /opt/matrix-cantibeam/data
cd /opt/matrix-cantibeam

docker run --rm -v "$PWD/data:/data" \
  -e MATRIX_HOMESERVER_URL=http://synapse:8008 \
  -e MATRIX_DOMAIN=example.org \
  -e BRIDGE_ADDRESS=http://matrix-cantibeam:29345 \
  -e BRIDGE_ADMIN=@you:example.org \
  ghcr.io/dib0/matrix-cantibeam:latest
```

| Setting | Meaning | Lands in `config.yaml` as |
|---|---|---|
| `MATRIX_HOMESERVER_URL` | Where the bridge reaches your Matrix server. A plain `http://` address inside your own network is fine. | `homeserver.address` |
| `MATRIX_DOMAIN` | Your server name: the part after the colon in `@you:example.org`. All users of it may use the bridge. | `homeserver.domain`, `bridge.permissions` |
| `BRIDGE_ADDRESS` | Where your Matrix server reaches the bridge, on port 29345. | `appservice.address` |
| `BRIDGE_ADMIN` | Your own Matrix user, who gets the admin commands. | `bridge.permissions` |
| `CANTIBEAM_PORTAL_URL` | Only for a portal you host yourself. Default: `https://portal.cantibeam.com`. | `network.portal_url` |

The container writes `data/config.yaml` and stops. It already points the database and the log into `/data`.

### 2. Check the configuration

Open `data/config.yaml`. If you gave the settings above, it is ready; look at least at these:

```yaml
network:
    portal_url: https://portal.cantibeam.com   # your portal
homeserver:
    address: http://synapse:8008               # bridge -> Matrix server
    domain: example.org
appservice:
    address: http://matrix-cantibeam:29345     # Matrix server -> bridge
    hostname: 0.0.0.0
    port: 29345
bridge:
    permissions:
        "*": relay                             # leave as is; the bridge has no relay
        "example.org": user                    # who may sign in
        "@you:example.org": admin
```

The rest of the file is explained in its own comments, and in [Configuration](#configuration) below.

### 3. Second start: write the registration

```sh
docker run --rm -v "$PWD/data:/data" ghcr.io/dib0/matrix-cantibeam:latest
```

This writes `data/registration.yaml`, the file that introduces the bridge to your Matrix server, and stops.

### 4. Tell your Matrix server

Your Matrix server has to read `registration.yaml`. Copy it to the server, or map the same folder into the server's
container, and then:

- **Synapse**: add its path to `homeserver.yaml` and restart Synapse.

  ```yaml
  app_service_config_files:
    - /data/matrix-cantibeam/registration.yaml
  ```

- **Dendrite**: add its path to `dendrite.yaml` and restart Dendrite.

  ```yaml
  app_service_api:
    config_files:
      - /data/matrix-cantibeam/registration.yaml
  ```

- **Conduit, continuwuity, Tuwunel**: no file is needed. In the server's admin room send
  `!admin appservices register` followed by the contents of `registration.yaml` in a code block.

If you later change `appservice.address`, the bot's name or the user name template, delete `registration.yaml`, run
step 3 again and give the new file to your Matrix server.

### 5. Run it

```sh
docker run -d --name matrix-cantibeam --restart unless-stopped \
  -v "$PWD/data:/data" \
  -p 127.0.0.1:29345:29345 \
  ghcr.io/dib0/matrix-cantibeam:latest
```

The `-p` line is for a Matrix server that runs on the same machine outside Docker (then `BRIDGE_ADDRESS` is
`http://127.0.0.1:29345`). When the Matrix server is a container too, put both on one Docker network instead
(`--network your-matrix-network`), leave `-p` out, and use the container name as in the examples above.

`docker logs matrix-cantibeam` should end with `Bridge started`.

The container does not run the bridge as root: it uses the owner of `config.yaml`, or user 1337 when that is root, and
makes that user the owner of the data folder. To choose yourself, add `-e UID_GID=1000:1000`.

### With Docker Compose

[`docker-compose.example.yaml`](docker-compose.example.yaml) holds the same thing. Copy it to
`docker-compose.yaml`, change the marked lines, and run `docker compose up` twice (steps 1 and 3; it stops by itself
each time), do step 4, then `docker compose up -d`.

### The image

The image `ghcr.io/dib0/matrix-cantibeam` is built by this repository's GitHub workflow on every push to `main`
(tag `latest`) and for every version tag (`v1.2.3` gives `1.2.3`), for amd64 and arm64. Its name follows the
repository's name. To build it yourself instead:

```sh
docker build -t matrix-cantibeam .
```

and use `matrix-cantibeam` wherever these instructions say `ghcr.io/dib0/matrix-cantibeam:latest`.

To update: `docker pull ghcr.io/dib0/matrix-cantibeam:latest`, then remove and start the container again (step 5).
Your data folder stays.

## Signing in

1. In your Matrix client, start a chat with the bridge bot: `@cantibeambot:example.org` (with your own server name).
2. Send `login`.
3. The bot answers with an address on the portal. Open it in your browser, sign in to the portal if asked, and choose
   *Link the bridge*.
4. The portal shows a code. Send that code to the bot. It works once, for two minutes.
5. The bot asks for your chat password: the one you chose for the Cantibeam chat, not your portal password. Send it.
   The bot removes that message from the room straight away.

Your chats now arrive as room invitations, each with its latest messages (`initial_messages`, 50 by default, and
every unread one). They are also gathered in a space called *Cantibeam*.

Other things to send to the bot:

| Command | What it does |
|---|---|
| `search <part of a name>` | Lists the members of your organisation. |
| `start-chat <name>` | Opens the chat with one member. Use the name exactly, or the id that `search` shows. |
| `list-logins` | Shows who you are signed in as. |
| `logout <login id>` | Signs out and removes the bridge's link on the portal. |
| `help` | Everything else. |

If you choose a new chat password on the portal, your chat keys change and the bridge stops with a notice. Sign in
again.

## Configuration

`config.yaml` is the framework's standard bridge configuration with a `network` section for Cantibeam on top. The
bridge rewrites the file on start, so new options appear by themselves with their defaults.

### The Cantibeam part

```yaml
network:
    # The address of the Cantibeam Portal whose chat is bridged.
    portal_url: https://portal.cantibeam.com
    # The name the bridge gets in the portal's list of linked apps.
    device_name: Matrix bridge
    # Seconds between two looks for new messages. The portal's own apps look every 4 seconds.
    poll_interval: 5
    # How many of the latest messages of a chat are brought along when its Matrix room is made.
    # Unread messages always come along.
    initial_messages: 50
    # How Cantibeam members are named in Matrix. {{.Name}} is the member's name on the portal.
    displayname_template: "{{.Name}} (Cantibeam)"
```

One bridge talks to one portal. All its users belong on that portal; they may be in different organisations.

### The general part

The settings most people touch:

- `bridge.permissions`: who may use the bridge. `user` may sign in, `admin` also gets the admin commands.
- `bridge.personal_filtering_spaces`: set to `false` if you do not want the *Cantibeam* space.
- `database`: SQLite in `/data` by default. For Postgres set `type: postgres` and the `uri`.
- `logging`: by default to the container's output and to `/data/logs/bridge.log`.

The framework's own documentation covers the rest:
[bridge setup](https://docs.mau.fi/bridges/go/setup.html),
[registering the bridge](https://docs.mau.fi/bridges/general/registering-appservices.html),
[double puppeting](https://docs.mau.fi/bridges/general/double-puppeting.html).

### Your own messages from other devices

What you write in the Cantibeam app or on the portal also appears in the room. Without further setup it is posted by
a second user that carries your name, for example *Olivia Owner (Cantibeam)*. With
[double puppeting](https://docs.mau.fi/bridges/general/double-puppeting.html) the bridge posts it as your own Matrix
user instead, and reading on another device marks the room as read for you.

### Matrix encryption

To encrypt the bridged rooms between the bridge and your devices, set in `config.yaml`:

```yaml
encryption:
    allow: true
    default: true
```

and restart the bridge. See [end-to-bridge encryption](https://docs.mau.fi/bridges/general/end-to-bridge-encryption.html)
for what your Matrix server needs. The image is built with the pure Go encryption library (goolm).

## Troubleshooting

- **The bot does not answer.** Your Matrix server cannot reach the bridge, or does not know it. Check
  `appservice.address` from the Matrix server's point of view, that the server was restarted after step 4, and
  `docker logs matrix-cantibeam`.
- **"The homeserver is outdated".** The framework wants a recent Matrix server (Matrix 1.4 or later). Update the
  server. On a server that works but reports an older version, such as Dendrite, start the bridge with
  `-e BRIDGE_ARGS=--ignore-unsupported-server`.
- **"The portal did not accept this code."** Codes work once and for two minutes. Send `login` again.
- **The portal says the link request is not valid.** The portal is older than the chat bridge support.
- **A message says its key was not shared with you.** You were added to a chat while none of its members was online.
  The key arrives when one of them opens their chats; the bridge then also passes the key on to others who wait.
- **Deleting or reading in Matrix does not reach Cantibeam.** Your Matrix server has to send redactions and read
  receipts to the bridge. Dendrite does not.
- **Nothing arrives.** Look at `data/logs/bridge.log`. Lines with `Looking for news failed` say why the portal could
  not be reached.

## Development

Go 1.27 and a C compiler (for SQLite) are needed.

```sh
go build -tags goolm ./cmd/matrix-cantibeam
go test ./...
```

- `pkg/cantibeam`: the portal's chat protocol: linking, tokens, the chat calls, and the chat's encryption. Its tests
  use the portal's own test vectors (`testdata/chat-vectors.json`) and an in-memory portal.
- `pkg/connector`: the bridge itself, on the framework's `bridgev2`.
- `go test ./pkg/cantibeam -run TestAgainstPortal` does the bridge's work against a real portal when the environment
  names one; see the comment above that test.

## Licence

MIT, see [LICENSE](LICENSE). The bridge links against mautrix-go (MPL-2.0).
