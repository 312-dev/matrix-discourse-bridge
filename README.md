# matrix-discourse-bridge

A Matrix puppeting bridge for [Discourse](https://www.discourse.org) forums,
built on [mautrix-go bridgev2](https://github.com/mautrix/go). You sign in with
your own forum account, and your topics, personal messages and chats become
Matrix rooms. It works with any forum whose admin lets apps sign in, and one
bridge can hold accounts on several forums.

| On the forum | In Matrix |
|---|---|
| Topic | Room, one message per post |
| Personal message | Room with the people in it |
| Chat channel, direct message, group chat | Room or DM |
| Chat thread | Thread |
| Reply to a post | Reply |
| Like, reaction | Reaction |
| Poll | Poll, with voting and results both ways |
| Quote, spoiler, code, table, link preview | The Matrix equivalent, or readable text |
| Upload | File, image, video or audio message |

New messages, edits, deletions, reactions and read state go both ways, as does
typing in chats. You can start topics, personal messages and chats from Matrix.

## Which topics

A busy forum has far more topics than anyone wants as rooms. By default you get
the ones you watch, track or posted in, plus your personal messages. Setting a
topic or category to Watching or Tracking on the forum adds it here too. A
category you muted there stays out, even where you posted, except for its topics
that you watch, track or add by link.

To get every topic of a category, send the bridge bot:

- `categories` lists the categories and which you follow.
- `follow <category>` adds all topics of one. `follow <link to a topic>` adds
  just that topic.
- `unfollow <category>` goes back to the default and removes the rooms that were
  only there for the category.

Rooms for topics you do not watch start out muted. Deleting a topic's room hides
the topic from the bridge and changes nothing on the forum.

## Signing in

Send `login` to the bot, or use a client that supports bridgev2's provisioning
API. Enter the forum's address, open the link, and approve the request with your
forum account. Current forums show a short code to enter. Older ones show a long
code to paste back. The bridge gets a key for your account, which you can revoke
at any time in the forum's preferences under Apps, and which `logout` revokes.

The forum's admin decides who may do this with the setting
`user api key allowed groups`.

## Limits

Discourse limits how many requests an app may make for each person: 50 a minute
and 4,000 a day from version 2026.9, before that 20 and 2,880. The bridge picks
the right ones by the forum's version and stays inside them. Live updates arrive
over one long-lived connection and normally take well under a second. When you
have not used the bridge for a while, short pauses in that connection save
requests: a message can then take up to 4 seconds, 15 on older forums, and about
a minute if a day's requests are nearly used up.

A first sync with many topics takes a few minutes for the same reason.

Known gaps:

- On homeservers without batch sending (all but Beeper's), history stops at
  `backfill.max_initial_messages`. A long topic then has its opening post and
  its newest ones.
- Someone else's reactions to older posts appear only once something about the
  post changes. Fetching them takes a request per post.
- Ranked-choice polls and polls with more than 20 options are shown as text.
- Moderation tools, bookmarks and Discourse's own encrypted messages are not
  bridged.

## Running

```sh
./build.sh
./matrix-discourse-bridge -e -c config.yaml   # writes an example to edit
./matrix-discourse-bridge -g -c config.yaml -r registration.yaml
# install registration.yaml in your homeserver, then
./matrix-discourse-bridge -c config.yaml
```

Set `backfill.enabled: true`. Without it, rooms start empty.

`docker build -t matrix-discourse-bridge .` makes a Docker image. It writes the
config on its first start and the registration on the second, then runs the
bridge as uid 1337 with `/data` mounted. Releases have binaries for Linux (amd64,
arm64, arm) and macOS (arm64).

The settings under `network` are described in
[the example config](pkg/connector/example-config.yaml). People's forum keys are
in the bridge's database, so protect that file like a password.

By default the bridge refuses forums and files on private network addresses, so
that nobody can use it to reach machines behind it. `allow_private_addresses`
turns that off.

## For client developers

Besides bridgev2's provisioning API, under `/_matrix/provision`:

- `GET v3/discourse/categories?login_id=…` returns the forum's title and its
  `categories`, each with `id`, `parent_id`, `name`, `path`, `color`, `topics`,
  `level`, `all`, `can_start_topics` and `portal_id`.
- `PUT v3/discourse/categories/{id}?login_id=…` with `{"all": true}` follows every
  topic of a category, and `false` stops that.

`create_group` has the types `topic` (`name` is the title,
`parent.portal_id` a category's `portal_id`), `message` (`name` and
`participants`) and `chat` (`participants`, `name` optional). Topics and messages
exist on the forum once the first message is sent.

## Layout

- `pkg/discourse` is a client for Discourse: sign-in, API, live updates and
  request limits. It does not depend on mautrix.
- `pkg/connector` is the bridgev2 network connector.
- `dev` has a throwaway forum and homeserver, and the end-to-end tests.

## License

AGPL-3.0-or-later, like the mautrix bridges it is built on. The list of emoji
names is [MIT-licensed](pkg/discourse/emoji-license.md). Not affiliated with
Discourse.
