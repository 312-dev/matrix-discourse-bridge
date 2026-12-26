# Testing

The unit tests need nothing: `go test -tags goolm ./...`. The rest runs against a throwaway
Discourse and Synapse in Docker. Both use fixed, public passwords and listen on
localhost only. They need about 3 GB of memory together.

```sh
dev/forum/forum.sh up                     # http://localhost:8090, takes a few minutes
dev/forum/forum.sh seed > /tmp/seed.json  # users, topics, a chat channel, app keys
dev/matrix/matrix.sh up /tmp/bridge       # Synapse on 8018, the bridge on 29342
dev/e2e.py /tmp/seed.json /tmp/bridge
dev/matrix/matrix.sh down /tmp/bridge
dev/forum/forum.sh down
```

`e2e.py` signs in through a browser session on the forum and through the
provisioning API on the bridge, then checks both sides of every feature. Name
sections to run only those. They share one account's request limit, so run them
one after another. A run takes about five minutes.

Two parts run only when asked for. `E2E_PASTE=1` hides the forum's support for
short codes, for the sign-in of older forums. The section `likes` needs a forum
without the reactions plugin.

`forum.sh` takes `DISCOURSE_TAG` for the version, `REQS_PER_MINUTE` and
`REQS_PER_DAY` for the limits, and `FORUM_NAME` and `FORUM_PORT` for a second
forum next to the first. With `NO_REACTIONS=1`, `seed` turns the reactions
plugin off.

The live tests of the client measure how fast updates arrive and what they cost:

```sh
DISCOURSE_TEST_SEED=/tmp/seed.json go test -tags goolm ./pkg/discourse -run Live -v
```

They use up a minute's requests on purpose. `DISCOURSE_TEST_OLD_LIMITS=1` expects
the limits from before Discourse 2026.9.
