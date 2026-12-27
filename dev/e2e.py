#!/usr/bin/env python3
"""End-to-end test: a forum, a homeserver and the bridge between them.

    e2e.py SEED.json BRIDGE_DIR [SECTION...]

See dev/README.md for what has to run first. Without sections, all run in
order. "signin" has to have run once for the others to work, and "signout"
undoes it. E2E_PASTE=1 hides the forum's support for short codes, as on older
ones. "likes" runs only by name, against a forum seeded with NO_REACTIONS=1.
"""

import base64
import functools
import http.cookiejar
import http.server
import json
import os
import re
import secrets
import struct
import subprocess
import sys
import threading
import time
import traceback
import urllib.error
import urllib.parse
import urllib.request
import zlib
from pathlib import Path

HERE = Path(__file__).resolve().parent
SEED = json.loads(Path(sys.argv[1]).read_text())
BRIDGE_DIR = Path(sys.argv[2]).resolve()
FORUM = SEED["url"]
HOMESERVER = "http://localhost:8018"
BRIDGE = "http://localhost:29342"
PASTE = bool(os.environ.get("E2E_PASTE"))
# The forum as the bridge knows it.
PUBLIC = "http://localhost:8099" if PASTE else FORUM
HOST = PUBLIC.split("//")[1]
BOT = "@discoursebot:localhost"
RUN = secrets.token_hex(3)

passed, failed = [], []


def call(method, url, body=None, headers=None, opener=None, raw=False, timeout=60):
    headers = dict(headers or {})
    if body is not None and not isinstance(body, bytes):
        body = json.dumps(body).encode()
        headers.setdefault("Content-Type", "application/json")
    request = urllib.request.Request(url, data=body, method=method, headers=headers)
    try:
        with (opener or urllib.request.build_opener()).open(request, timeout=timeout) as resp:
            data = resp.read()
            return resp.status, data if raw else (json.loads(data) if data.strip() else {})
    except urllib.error.HTTPError as err:
        data = err.read()
        try:
            return err.code, json.loads(data)
        except ValueError:
            return err.code, {"text": data[:300].decode(errors="replace")}


def wait_for(what, get, timeout=25, every=0.25):
    """Waits until get() returns something true, and returns that."""
    end = time.time() + timeout
    while True:
        value = get()
        if value:
            return value
        if time.time() > end:
            raise AssertionError(f"never happened: {what}")
        time.sleep(every)


def expect(condition, what):
    if not condition:
        raise AssertionError(what)


def png(width, height):
    def chunk(kind, data):
        return struct.pack(">I", len(data)) + kind + data + struct.pack(">I", zlib.crc32(kind + data))

    rows = b"".join(b"\0" + secrets.token_bytes(3) * width for _ in range(height))
    return (b"\x89PNG\r\n\x1a\n" + chunk(b"IHDR", struct.pack(">IIBBBBB", width, height, 8, 2, 0, 0, 0))
            + chunk(b"IDAT", zlib.compress(rows)) + chunk(b"IEND", b""))


class OldForum(http.server.BaseHTTPRequestHandler):
    """Passes everything on to the forum, except that it can do short codes."""

    def forward(self):
        body = self.rfile.read(int(self.headers.get("Content-Length") or 0)) or None
        headers = {k: v for k, v in self.headers.items() if k.lower() not in ("host", "accept-encoding", "connection")}
        request = urllib.request.Request(FORUM + self.path, data=body, method=self.command, headers=headers)
        try:
            resp = urllib.request.urlopen(request, timeout=60)
        except urllib.error.HTTPError as err:
            resp = err
        self.send_response(resp.status)
        for key, value in resp.headers.items():
            if key.lower() not in ("auth-api-device-code", "transfer-encoding", "connection"):
                self.send_header(key, value)
        self.send_header("Connection", "close")
        self.end_headers()
        while self.command != "HEAD" and (chunk := resp.read1(65536)):
            self.wfile.write(chunk)
            self.wfile.flush()

    do_GET = do_POST = do_PUT = do_DELETE = do_HEAD = forward

    def log_message(self, *args):
        pass


class ForumUser:
    """Someone on the forum, acting with an app key."""

    def __init__(self, name):
        self.name, self.id = name, SEED["users"][name]["id"]
        self.headers = {"User-Api-Key": SEED["users"][name]["key"], "User-Api-Client-Id": "e2e-" + name}

    def call(self, method, path, body=None, ok=True):
        for _ in range(8):
            status, data = call(method, FORUM + path, body, self.headers)
            if status != 429:
                break
            time.sleep(4)
        if ok and status >= 400:
            raise AssertionError(f"{self.name}: {method} {path}: {status} {data}")
        return data

    def post(self, topic, raw, **extra):
        return self.call("POST", "/posts.json", {"topic_id": topic, "raw": raw, **extra})

    def say(self, channel, message, **extra):
        return self.call("POST", f"/chat/{channel}.json", {"message": message, **extra})["message_id"]

    def upload(self, data, kind):
        boundary = secrets.token_hex(16)
        parts = [f'--{boundary}\r\nContent-Disposition: form-data; name="{k}"\r\n\r\n{v}\r\n'.encode()
                 for k, v in (("type", kind), ("synchronous", "true"))]
        parts.append(f'--{boundary}\r\nContent-Disposition: form-data; name="file"; filename="shot.png"\r\n'
                     f'Content-Type: image/png\r\n\r\n'.encode() + data + f"\r\n--{boundary}--\r\n".encode())
        status, answer = call("POST", FORUM + "/uploads.json", b"".join(parts),
                              {**self.headers, "Content-Type": "multipart/form-data; boundary=" + boundary})
        expect(status == 200, f"upload: {status} {answer}")
        return answer

    def posts(self, topic):
        return self.call("GET", f"/t/{topic}/1000000.json?include_raw=true")["post_stream"]["posts"]

    def messages(self, channel):
        return self.call("GET", f"/chat/api/channels/{channel}/messages.json?page_size=50")["messages"]


@functools.lru_cache
class Browser:
    """The forum in a browser, signed in with a password. One session per person: forums limit sign-ins."""

    def __init__(self, name):
        self.opener = urllib.request.build_opener(urllib.request.HTTPCookieProcessor(http.cookiejar.CookieJar()))
        self.csrf = ""
        self.csrf = self.call("GET", "/session/csrf.json")["csrf"]
        answer = self.call("POST", "/session.json", {"login": name, "password": SEED["users"][name]["password"]})
        expect("error" not in answer, f"browser sign-in failed: {answer}")
        self.csrf = self.call("GET", "/session/csrf.json")["csrf"]

    def call(self, method, path, body=None):
        status, data = call(method, FORUM + path, body, {
            "X-CSRF-Token": self.csrf, "X-Requested-With": "XMLHttpRequest", "Accept": "application/json",
        }, self.opener)
        expect(status < 400, f"browser: {method} {path}: {status} {data}")
        return data


class MatrixUser:
    def __init__(self, name):
        _, login = call("POST", HOMESERVER + "/_matrix/client/v3/login", {
            "type": "m.login.password", "identifier": {"type": "m.id.user", "user": name}, "password": name,
        })
        self.token, self.mxid = login["access_token"], login["user_id"]
        self.headers = {"Authorization": "Bearer " + self.token}
        self.rooms, self.ephemeral, self.left, self.lock = {}, [], set(), threading.Lock()
        self.since = None
        self.sync(0)
        threading.Thread(target=self.loop, daemon=True).start()

    def call(self, method, path, body=None, base=HOMESERVER + "/_matrix/client", ok=True, **kw):
        status, data = call(method, base + path, body, self.headers, **kw)
        if ok and status >= 400:
            raise AssertionError(f"matrix: {method} {path}: {status} {data}")
        return data

    def loop(self):
        while True:
            try:
                self.sync(20000)
            except Exception:
                time.sleep(1)

    def sync(self, timeout):
        query = {"timeout": timeout, "filter": json.dumps({"room": {"timeline": {"limit": 1000}}})}
        if self.since:
            query["since"] = self.since
        data = self.call("GET", "/v3/sync?" + urllib.parse.urlencode(query), timeout=60)
        with self.lock:
            rooms = data.get("rooms", {})
            for room_id, room in rooms.get("invite", {}).items():
                call("POST", HOMESERVER + f"/_matrix/client/v3/join/{urllib.parse.quote(room_id)}", {}, self.headers)
            for room_id in rooms.get("leave", {}):
                self.left.add(room_id)
                self.rooms.pop(room_id, None)
            for room_id, update in rooms.get("join", {}).items():
                self.left.discard(room_id)
                room = self.rooms.setdefault(room_id, Room(self, room_id))
                for event in update.get("state", {}).get("events", []):
                    room.state[(event["type"], event["state_key"])] = event
                for event in update["timeline"]["events"]:
                    if "state_key" in event:
                        room.state[(event["type"], event["state_key"])] = event
                    if event["event_id"] not in room.ids:
                        room.ids.add(event["event_id"])
                        room.events.append(event)
                for event in update.get("ephemeral", {}).get("events", []):
                    self.ephemeral.append((room_id, event))
        self.since = data["next_batch"]

    def provision(self, method, path, body=None, ok=True, timeout=90):
        path += ("&" if "?" in path else "?") + "user_id=" + urllib.parse.quote(self.mxid)
        return self.call(method, path, body, base=BRIDGE + "/_matrix/provision", ok=ok, timeout=timeout)

    def find(self, portal_id):
        """The rooms of a topic or channel. There should never be two."""
        with self.lock:
            return [room for room in self.rooms.values() if room.portal_id() == portal_id]

    def room(self, kind, entity, timeout=90):
        portal_id = f"{kind}:{HOST}:{entity}"
        return wait_for(f"a room for {portal_id}", lambda: self.find(portal_id), timeout)[0]


class Room:
    def __init__(self, user, room_id):
        self.user, self.id = user, room_id
        self.state, self.events, self.ids = {}, [], set()

    def portal_id(self):
        for (kind, _), event in self.state.items():
            if kind == "m.bridge":
                return event["content"].get("channel", {}).get("id")

    def get(self, kind, key=""):
        return self.state.get((kind, key), {}).get("content", {})

    def name(self):
        return self.get("m.room.name").get("name")

    def send(self, content, kind="m.room.message"):
        path = f"/v3/rooms/{urllib.parse.quote(self.id)}/send/{kind}/{secrets.token_hex(8)}"
        return self.user.call("PUT", path, content)["event_id"]

    def text(self, body, html=None, **extra):
        content = {"msgtype": "m.text", "body": body, **extra}
        if html:
            content.update(format="org.matrix.custom.html", formatted_body=html)
        return self.send(content)

    def edit(self, event_id, body, html=None):
        new = {"msgtype": "m.text", "body": body}
        if html:
            new.update(format="org.matrix.custom.html", formatted_body=html)
        return self.send({**new, "body": "* " + body, "m.new_content": new,
                          "m.relates_to": {"rel_type": "m.replace", "event_id": event_id}})

    def react(self, event_id, key):
        return self.send({"m.relates_to": {"rel_type": "m.annotation", "event_id": event_id, "key": key}}, "m.reaction")

    def redact(self, event_id):
        path = f"/v3/rooms/{urllib.parse.quote(self.id)}/redact/{event_id}/{secrets.token_hex(8)}"
        return self.user.call("PUT", path, {})["event_id"]

    def history(self):
        """The whole timeline, oldest first."""
        events, start = [], ""
        while True:
            data = self.user.call("GET", f"/v3/rooms/{urllib.parse.quote(self.id)}/messages?dir=b&limit=500{start}")
            events += data["chunk"]
            if not data.get("end") or not data["chunk"]:
                return events[::-1]
            start = "&from=" + data["end"]

    def seen(self, text, **where):
        return [e for e in list(self.events) if e["type"] == "m.room.message"
                and text in e["content"].get("body", "") and "m.new_content" not in e["content"]
                and all(e.get(k) == v for k, v in where.items())]

    def message(self, text, timeout=25):
        found = wait_for(f"{text!r} in {self.name()}", lambda: self.seen(text), timeout)
        return found[0]

    def related(self, event_id, rel_type):
        return [e for e in list(self.events)
                if e["content"].get("m.relates_to", {}).get("rel_type") == rel_type
                and e["content"]["m.relates_to"].get("event_id") == event_id]

    def redacted(self, event_id):
        return any(e["type"] == "m.room.redaction" and event_id in (e.get("redacts"), e["content"].get("redacts"))
                   for e in list(self.events))

    def error(self, event_id, timeout=25):
        """The bridge's notice that a message did not get through."""
        def get():
            for e in list(self.events):
                relation = e["content"].get("m.relates_to", {}).get("m.in_reply_to", {})
                if e["sender"].startswith("@discoursebot") and relation.get("event_id") == event_id:
                    return e["content"]["body"]
        return wait_for("an error notice", get, timeout)


def ghost(name):
    return f"@discourse_{HOST.replace(':', '=3a')}__{SEED['users'][name]['id']}:localhost"


def reply_to(event):
    return event["content"].get("m.relates_to", {}).get("m.in_reply_to", {}).get("event_id")


# ---- sections ----


def signin():
    flows = alice.provision("GET", "/v3/login/flows")["flows"]
    expect([f["id"] for f in flows] == ["forum"], f"flows: {flows}")
    step = alice.provision("POST", "/v3/login/start/forum")
    expect(step["type"] == "user_input", step)
    login = step["login_id"]
    step = alice.provision("POST", f"/v3/login/step/{login}/{step['step_id']}/user_input", {"address": HOMESERVER})
    expect(step["type"] == "user_input" and "no Discourse forum" in step["instructions"], f"wrong address: {step}")
    step = alice.provision("POST", f"/v3/login/step/{login}/{step['step_id']}/user_input", {"address": PUBLIC})
    browser = Browser("alice")
    if step["type"] == "display_and_wait":
        code = step["display_and_wait"]["data"]
        print("   code", code, "|", step["instructions"])
        result = {}
        waiter = threading.Thread(target=lambda: result.update(alice.provision(
            "POST", f"/v3/login/step/{login}/{step['step_id']}/display_and_wait")))
        waiter.start()
        shown = browser.call("POST", "/user-api-key/activate.json", {"code": code})
        expect(shown["device_auth"]["application_name"] == "Matrix", shown)
        browser.call("POST", "/user-api-key/device/authorize.json", {"approval_token": shown["approval_token"]})
        waiter.join(60)
    else:
        print("   paste |", step["instructions"])
        url = re.search(r"https?://\S+", step["instructions"]).group()
        params = dict(urllib.parse.parse_qsl(urllib.parse.urlsplit(url).query))
        payload = browser.call("POST", "/user-api-key.json", params)["payload"]
        step = alice.provision("POST", f"/v3/login/step/{login}/{step['step_id']}/user_input", {"code": "bm9wZQ=="})
        expect("not the code" in step["instructions"] and url in step["instructions"], f"wrong code: {step}")
        result = alice.provision("POST", f"/v3/login/step/{login}/{step['step_id']}/user_input", {"code": payload})
    expect(result.get("type") == "complete", f"sign-in ended with {result}")
    whoami = alice.provision("GET", "/v3/whoami")
    expect(len(whoami["logins"]) == 1, whoami)


def first_sync():
    for kind, entity in [("topic", TOPICS["watched"]), ("topic", TOPICS["poll"]), ("topic", TOPICS["long"]),
                         ("topic", TOPICS["pm"]), ("chat", LOUNGE)]:
        room = alice.room(kind, entity)
        print("  ", room.portal_id(), "|", room.name(), "|", (room.get("m.room.topic").get("topic") or "").replace("\n", " / "))
    expect(not alice.find(f"topic:{HOST}:{TOPICS['unfollowed']}"), "an unfollowed topic got a room")


def history():
    """The opening post and the newest ones, as Synapse cannot add older ones later."""
    room = alice.room("topic", TOPICS["long"])
    stream = bob.call("GET", f"/t/{TOPICS['long']}.json")["post_stream"]["stream"]
    count = min(len(stream), 30)

    def bodies():
        return [e["content"].get("body", "") for e in room.history() if e["type"] == "m.room.message"]
    wait_for(f"{count} posts of the long topic", lambda: len(bodies()) >= count, 60, 2)
    posts = {p["id"]: p for p in bob.posts(TOPICS["long"])}
    first = bob.call("GET", f"/posts/{stream[0]}.json")["raw"]
    newest = [posts[i]["raw"] for i in stream[-10:] if i in posts]
    expect(bodies()[0][:20] == first[:20], f"starts with {bodies()[0]!r}, not {first!r}")
    expect([b[:15] for b in bodies()[-len(newest):]] == [n[:15] for n in newest], f"ends with {bodies()[-10:]}")
    expect(len(bodies()) == count, f"{len(bodies())} messages, not {count}")
    print("  ", len(stream), "posts on the forum,", count, "in the room")


def topic_live():
    topic = TOPICS["watched"]
    room = alice.room("topic", topic)
    first = bob.post(topic, f"**Live** post {RUN} for @alice with a [link](https://example.com/x)")
    event = room.message(f"post {RUN}")
    expect(event["sender"] == ghost("bob"), f"sender {event['sender']}")
    html = event["content"].get("formatted_body", "")
    expect("<strong>Live</strong>" in html and 'href="https://example.com/x"' in html, html)
    expect(event["content"].get("m.mentions", {}).get("user_ids") == [alice.mxid], event["content"].get("m.mentions"))
    expect(room.get("m.room.member", ghost("bob")).get("displayname"), "the ghost has no name")
    expect(room.get("m.room.member", ghost("bob")).get("avatar_url"), "the ghost has no picture")

    bob.post(topic, f"A reply {RUN} from bob", reply_to_post_number=first["post_number"])
    expect(reply_to(room.message(f"reply {RUN}")) == event["event_id"], "the reply is not a reply")

    bob.call("PUT", f"/posts/{first['id']}.json", {"post": {"raw": f"Live post {RUN}, now edited"}})
    edit = wait_for("the edit", lambda: room.related(event["event_id"], "m.replace"))[0]
    expect("now edited" in edit["content"]["m.new_content"]["body"], edit)

    bob.call("POST", "/posts.json", {
        "topic_id": topic, "raw": f'[quote="bob, post:{first["post_number"]}, topic:{topic}"]\nquoted words\n[/quote]\n\nAn answer {RUN}'})
    html = room.message(f"answer {RUN}")["content"].get("formatted_body", "")
    expect("<blockquote>" in html and "quoted words" in html, html)

    gone = bob.post(topic, f"This will go {RUN}")
    event = room.message(f"will go {RUN}")
    bob.call("DELETE", f"/posts/{gone['id']}.json")
    wait_for("the deletion", lambda: room.redacted(event["event_id"]))


def topic_send():
    topic = TOPICS["watched"]
    room = alice.room("topic", topic)

    def find(text):
        return wait_for(f"{text!r} on the forum", lambda: [p for p in bob.posts(topic) if text in p["raw"]], every=2)[-1]

    sent = room.text(f"From matrix {RUN} bold", f"From matrix {RUN} <strong>bold</strong><ul><li>one</li><li>two</li></ul>")
    post = find(f"From matrix {RUN}")
    expect(post["username"] == "alice", post["username"])
    expect("**bold**" in post["raw"] and re.search(r"^[-*] one$", post["raw"], re.M), post["raw"])

    bobs = bob.post(topic, f"Answer me {RUN} please")
    event = room.message(f"Answer me {RUN}")
    room.text(f"Answering {RUN} now", **{"m.relates_to": {"m.in_reply_to": {"event_id": event["event_id"]}}})
    expect(find(f"Answering {RUN}")["reply_to_post_number"] == bobs["post_number"], "not a reply on the forum")

    room.edit(sent, f"From matrix {RUN} changed")
    wait_for("the edit on the forum", lambda: f"From matrix {RUN} changed" in find(f"From matrix {RUN}")["raw"], every=2)

    # Editing starts from the text the bridge gave, so that has to hold the links.
    link = "[a story](https://example.com/some_story)"
    ALICE.post(topic, f"Alice wrote {link} on the forum {RUN}")
    mine = room.message(f"on the forum {RUN}")
    expect(link in mine["content"]["body"], mine["content"]["body"])
    room.edit(mine["event_id"], mine["content"]["body"].replace("on the forum", "and edited it"))
    wait_for("the edited post", lambda: f"and edited it {RUN}" in find(f"Alice wrote {link}")["raw"], every=2)

    going = room.text(f"Remove me {RUN} soon")
    post = find(f"Remove me {RUN}")
    room.redact(going)
    wait_for("the deletion on the forum",
             lambda: not [p for p in bob.posts(topic) if p["id"] == post["id"] and not p.get("user_deleted")], every=2)

    time.sleep(4)
    for text in (f"From matrix {RUN}", f"Answering {RUN}"):
        expect(len(room.seen(text)) == 1, f"{text!r} is in the room {len(room.seen(text))} times")

    event_id = room.text("ab")
    error = room.error(event_id)
    print("   refused:", error)
    expect("short" in error or "least" in error or "characters" in error, error)


def reactions():
    topic = TOPICS["watched"]
    room = alice.room("topic", topic)
    post = bob.post(topic, f"React to this {RUN}")
    event = room.message(f"React to this {RUN}")

    def on_forum():
        found = [p for p in bob.posts(topic) if p["id"] == post["id"]][0]
        return {r["id"]: r["count"] for r in found.get("reactions", [])}

    carol.call("PUT", f"/discourse-reactions/posts/{post['id']}/custom-reactions/clap/toggle.json")
    theirs = wait_for("carol's reaction", lambda: room.related(event["event_id"], "m.annotation"))[0]
    expect(theirs["sender"] == ghost("carol") and theirs["content"]["m.relates_to"]["key"].startswith("👏"), theirs)

    mine = room.react(event["event_id"], "❤️")
    wait_for("the like on the forum", lambda: on_forum() == {"clap": 1, "heart": 1}, every=2)
    room.react(event["event_id"], "👍")
    wait_for("the other reaction in place of it", lambda: on_forum() == {"clap": 1, "+1": 1}, every=2)
    wait_for("the first reaction to go", lambda: room.redacted(mine))
    last = [e for e in room.related(event["event_id"], "m.annotation") if e["sender"] == alice.mxid][-1]
    room.redact(last["event_id"])
    wait_for("the reaction to go on the forum", lambda: on_forum() == {"clap": 1}, every=2)
    refused = room.react(event["event_id"], "🦖")
    print("   refused:", room.error(refused))
    carol.call("PUT", f"/discourse-reactions/posts/{post['id']}/custom-reactions/clap/toggle.json")
    wait_for("carol's reaction to go", lambda: room.redacted(theirs["event_id"]), 90)


def likes():
    """Without the reactions plugin a like is all there is."""
    topic = TOPICS["watched"]
    room = alice.room("topic", topic)
    post = bob.post(topic, f"Like this {RUN} please")
    event = room.message(f"Like this {RUN}")

    def count():
        found = [p for p in bob.posts(topic) if p["id"] == post["id"]][0]
        return sum(a.get("count", 0) for a in found["actions_summary"] if a["id"] == 2)
    carol.call("POST", "/post_actions.json", {"id": post["id"], "post_action_type_id": 2})
    theirs = wait_for("carol's like", lambda: room.related(event["event_id"], "m.annotation"))[0]
    expect(theirs["sender"] == ghost("carol") and theirs["content"]["m.relates_to"]["key"].startswith("❤"), theirs)
    mine = room.react(event["event_id"], "👍")
    wait_for("my like on the forum", lambda: count() == 2, every=2)
    room.redact(mine)
    wait_for("my like to go", lambda: count() == 1, every=2)
    refused = room.react(event["event_id"], "👏")
    print("   refused:", room.error(refused))


def files():
    topic = TOPICS["watched"]
    room = alice.room("topic", topic)
    lounge = alice.room("chat", LOUNGE)
    picture = png(64, 48)
    for target, kind in ((room, "topic"), (lounge, "chat")):
        _, up = call("POST", HOMESERVER + "/_matrix/media/v3/upload?filename=pic.png", picture,
                     {**alice.headers, "Content-Type": "image/png"})
        target.send({"msgtype": "m.image", "body": f"A caption {RUN} here", "filename": "pic.png", "url": up["content_uri"],
                     "info": {"mimetype": "image/png", "size": len(picture), "w": 64, "h": 48}})
        if kind == "topic":
            post = wait_for("the picture post", lambda: [p for p in bob.posts(topic) if f"A caption {RUN}" in p["raw"]], every=2)[0]
            expect("![pic.png|64x48](upload://" in post["raw"] and "<img" in post["cooked"], post["raw"])
        else:
            message = wait_for("the picture in chat", lambda: [m for m in bob.messages(LOUNGE) if f"A caption {RUN}" in m["message"]], every=2)[0]
            expect(len(message["uploads"]) == 1 and message["uploads"][0]["width"] == 64, message["uploads"])

    upload = bob.upload(png(64, 48), "composer")
    bob.post(topic, f"Look at this {RUN}\n\n![shot|64x48]({upload['short_url']})")
    room.message(f"Look at this {RUN}")
    image = wait_for("the picture in the room", lambda: [
        e for e in room.events if e["content"].get("msgtype") == "m.image" and e["sender"] == ghost("bob")])[-1]
    info = image["content"]["info"]
    expect((info["w"], info["h"], info["mimetype"]) == (64, 48, "image/png"), info)
    mxc = image["content"]["url"][6:]
    status, data = call("GET", HOMESERVER + "/_matrix/client/v1/media/download/" + mxc, None, alice.headers, raw=True)
    expect(status == 200 and data[:4] == b"\x89PNG", f"download: {status}")

    bob.say(LOUNGE, f"chat picture {RUN}", upload_ids=[bob.upload(png(64, 48), "chat-composer")["id"]])
    lounge.message(f"chat picture {RUN}")
    wait_for("the chat picture", lambda: [
        e for e in lounge.events if e["content"].get("msgtype") == "m.image" and e["sender"] == ghost("bob")])


def polls():
    room = alice.room("topic", TOPICS["poll"])
    start = wait_for("the poll", lambda: [e for e in room.events if e["type"] == "org.matrix.msc3381.poll.start"])[0]
    poll = start["content"]["org.matrix.msc3381.poll.start"]
    print("  ", poll["question"]["org.matrix.msc1767.text"], [a["org.matrix.msc1767.text"] for a in poll["answers"]])

    def results(event_id):
        return alice.provision("GET", f"/v3/poll_results/{urllib.parse.quote(event_id)}?room_id={urllib.parse.quote(room.id)}")

    def vote(event_id, answer):
        room.send({"m.relates_to": {"rel_type": "m.reference", "event_id": event_id},
                   "org.matrix.msc3381.poll.response": {"answers": [answer]}}, "org.matrix.msc3381.poll.response")

    vote(start["event_id"], poll["answers"][1]["id"])
    wait_for("the vote to count", lambda: [a for a in results(start["event_id"])["answers"] if a.get("chosen")], every=2)
    chosen = [a["id"] for a in results(start["event_id"])["answers"] if a.get("chosen")]
    expect(chosen == [poll["answers"][1]["id"]], chosen)

    fallback = f"Which one {RUN}?\n1. Tea\n2. Coffee"
    mine = room.send({
        "org.matrix.msc1767.text": fallback, "body": fallback, "msgtype": "m.text",
        "org.matrix.msc3381.poll.start": {
            "kind": "org.matrix.msc3381.poll.disclosed", "max_selections": 1,
            "question": {"org.matrix.msc1767.text": f"Which one {RUN}?"},
            "answers": [{"id": "x1", "org.matrix.msc1767.text": "Tea"}, {"id": "x2", "org.matrix.msc1767.text": "Coffee"}],
        }}, "org.matrix.msc3381.poll.start")
    post = wait_for("the poll on the forum", lambda: [
        p for p in bob.posts(TOPICS["poll"]) if f"Which one {RUN}" in p["raw"]], every=2)[0]
    expect([o["html"] for o in post["polls"][0]["options"]] == ["Tea", "Coffee"], post["polls"])
    # The post is on the forum a moment before the bridge knows its number.
    wait_for("the bridge to know the poll", lambda: "answers" in alice.provision(
        "GET", f"/v3/poll_results/{urllib.parse.quote(mine)}?room_id={urllib.parse.quote(room.id)}", ok=False))
    bob.call("PUT", "/polls/vote.json", {"post_id": post["id"], "poll_name": "poll", "options": [post["polls"][0]["options"][1]["id"]]})
    answers = {a["id"]: a.get("voters") for a in results(mine)["answers"]}
    expect(answers == {"x1": 0, "x2": 1}, answers)
    vote(mine, "x1")
    wait_for("my vote on my poll", lambda: {a["id"]: a.get("voters") for a in results(mine)["answers"]} == {"x1": 1, "x2": 1}, every=2)


def chat():
    room = alice.room("chat", LOUNGE)
    first = bob.say(LOUNGE, f"**hello** chat {RUN} @alice")
    event = room.message(f"chat {RUN}")
    expect(event["sender"] == ghost("bob"), event["sender"])
    expect(alice.mxid in event["content"].get("m.mentions", {}).get("user_ids", []), event["content"])

    sent = room.text(f"hi from matrix {RUN}")

    def find(text):
        return wait_for(f"{text!r} in chat", lambda: [m for m in bob.messages(LOUNGE) if text in m["message"]], every=2)[-1]
    mine = find(f"hi from matrix {RUN}")
    expect(mine["user"]["username"] == "alice", mine["user"])

    room.edit(sent, f"hi from matrix {RUN} edited")
    wait_for("the edit in chat", lambda: "edited" in find(f"hi from matrix {RUN}")["message"], every=2)
    bob.call("PUT", f"/chat/api/channels/{LOUNGE}/messages/{first}", {"message": f"hello chat {RUN}, corrected"})
    wait_for("bob's edit", lambda: [e for e in room.related(event["event_id"], "m.replace") if "corrected" in e["content"]["body"]])

    bob.call("PUT", f"/chat/{LOUNGE}/react/{mine['id']}", {"react_action": "add", "emoji": "tada"})
    theirs = wait_for("bob's reaction", lambda: room.related(sent, "m.annotation"))[0]
    expect(theirs["content"]["m.relates_to"]["key"].startswith("🎉"), theirs)
    bob.call("PUT", f"/chat/{LOUNGE}/react/{mine['id']}", {"react_action": "remove", "emoji": "tada"})
    wait_for("bob's reaction to go", lambda: room.redacted(theirs["event_id"]))
    reaction = room.react(event["event_id"], "🦖")
    wait_for("my reaction in chat", lambda: find(f"hello chat {RUN}").get("reactions"), every=2)
    room.redact(reaction)
    wait_for("my reaction to go in chat", lambda: not find(f"hello chat {RUN}").get("reactions"), every=2)

    # A thread started on the forum, answered from Matrix.
    root = bob.say(LOUNGE, f"thread root {RUN}")
    root_event = room.message(f"thread root {RUN}")
    carol.say(LOUNGE, f"in the thread {RUN}", in_reply_to_id=root)
    inside = room.message(f"in the thread {RUN}")
    expect(inside["content"].get("m.relates_to", {}).get("rel_type") == "m.thread"
           and inside["content"]["m.relates_to"]["event_id"] == root_event["event_id"], inside["content"].get("m.relates_to"))
    thread = {"rel_type": "m.thread", "event_id": root_event["event_id"], "is_falling_back": True,
              "m.in_reply_to": {"event_id": inside["event_id"]}}
    room.text(f"answer in thread {RUN}", **{"m.relates_to": thread})
    thread_id = wait_for("the thread", lambda: find(f"thread root {RUN}").get("thread_id"))
    replies = wait_for("my answer in the thread", lambda: [
        m for m in bob.call("GET", f"/chat/api/channels/{LOUNGE}/threads/{thread_id}/messages.json?page_size=50")["messages"]
        if f"answer in thread {RUN}" in m["message"]], every=2)
    expect(replies[0]["user"]["username"] == "alice", replies)

    # A thread started on Matrix.
    root = room.text(f"my own root {RUN}")
    find(f"my own root {RUN}")
    room.text(f"first reply {RUN}", **{"m.relates_to": {"rel_type": "m.thread", "event_id": root, "is_falling_back": True,
                                                       "m.in_reply_to": {"event_id": root}}})
    thread_id = wait_for("my thread", lambda: find(f"my own root {RUN}").get("thread_id"), every=2)
    bob.say(LOUNGE, f"second reply {RUN}", thread_id=thread_id)
    second = room.message(f"second reply {RUN}")
    expect(second["content"].get("m.relates_to", {}).get("event_id") == root, second["content"])

    gone = bob.say(LOUNGE, f"oops {RUN}")
    event = room.message(f"oops {RUN}")
    bob.call("DELETE", f"/chat/api/channels/{LOUNGE}/messages/{gone}")
    wait_for("the deletion in chat", lambda: room.redacted(event["event_id"]))

    bob.call("POST", "/presence/update.json", {"client_id": "e2e-bob", "present_channels": [f"/chat-reply/{LOUNGE}"]})
    wait_for("bob typing", lambda: [e for r, e in alice.ephemeral if r == room.id and e["type"] == "m.typing"
                                    and ghost("bob") in e["content"]["user_ids"]])
    bob.call("POST", "/presence/update.json", {"client_id": "e2e-bob", "leave_channels": [f"/chat-reply/{LOUNGE}"]})
    time.sleep(3)
    for text in (f"hi from matrix {RUN}", f"answer in thread {RUN}", f"first reply {RUN}"):
        expect(len(room.seen(text)) == 1, f"{text!r} is in the room {len(room.seen(text))} times")


def reads():
    topic = TOPICS["watched"]
    room = alice.room("topic", topic)
    post = bob.post(topic, f"Unread {RUN} until seen")
    event = room.message(f"Unread {RUN}")
    before = [t for t in ALICE.call("GET", f"/t/{topic}.json").items() if t[0] == "last_read_post_number"]
    alice.call("POST", f"/v3/rooms/{urllib.parse.quote(room.id)}/receipt/m.read/{event['event_id']}", {})
    wait_for("the topic to be read on the forum",
             lambda: ALICE.call("GET", f"/t/{topic}.json").get("last_read_post_number") == post["post_number"], 30, 3)
    print("   read moved from", before[0][1], "to", post["post_number"])

    lounge = alice.room("chat", LOUNGE)
    message = bob.say(LOUNGE, f"unread chat {RUN}")
    event = lounge.message(f"unread chat {RUN}")
    alice.call("POST", f"/v3/rooms/{urllib.parse.quote(lounge.id)}/receipt/m.read/{event['event_id']}", {})
    wait_for("the chat to be read on the forum", lambda: ALICE.call(
        "GET", f"/chat/api/channels/{LOUNGE}.json")["channel"]["current_user_membership"]["last_read_message_id"] == message, 30, 3)


def new_topic():
    categories = alice.provision("GET", "/v3/discourse/categories")["categories"]
    plans = [c for c in categories if c["id"] == SEED["categories"]["plans"]][0]
    short = alice.provision("POST", "/v3/create_group/topic", {
        "name": {"name": "short"}, "parent": {"portal_id": plans["portal_id"]}}, ok=False)
    print("   refused:", short.get("error"))
    expect("at least" in short.get("error", ""), short)
    made = alice.provision("POST", "/v3/create_group/topic", {
        "name": {"name": f"A new topic from Matrix {RUN}"}, "parent": {"portal_id": plans["portal_id"]}})
    room = wait_for("the draft's room", lambda: alice.rooms.get(made["mxid"]))
    room.text(f"The first post of the topic {RUN}, long enough.")
    portal = wait_for("the draft to become a topic", lambda: (room.portal_id() or "").startswith("topic:") and room.portal_id())
    topic = int(portal.split(":")[-1])
    detail = bob.call("GET", f"/t/{topic}.json")
    expect(detail["title"] == f"A new topic from Matrix {RUN}" and detail["category_id"] == plans["id"], detail["title"])
    bob.post(topic, f"Welcome {RUN} to your topic")
    room.message(f"Welcome {RUN}")
    path = f"/v3/rooms/{urllib.parse.quote(room.id)}/state/m.room.name/"
    alice.call("PUT", path, {"name": f"A renamed topic from Matrix {RUN}"})
    wait_for("the new title", lambda: bob.call("GET", f"/t/{topic}.json")["title"] == f"A renamed topic from Matrix {RUN}", every=2)
    time.sleep(3)
    expect(len(alice.find(portal)) == 1, f"{len(alice.find(portal))} rooms for one topic")
    expect(len(room.seen(f"The first post of the topic {RUN}")) == 1, "the first post is there twice")


def new_message():
    found = alice.provision("POST", "/v3/search_users", {"query": "bob"})["results"]
    user = [u for u in found if u["id"].endswith(f"_{bob.id}")][0]
    direct = alice.provision("POST", f"/v3/create_dm/{urllib.parse.quote(user['id'])}")
    room = wait_for("the direct chat", lambda: alice.rooms.get(direct["dm_room_mxid"]))
    room.text(f"psst {RUN}")
    channel = int(room.portal_id().split(":")[-1])
    wait_for("the direct message", lambda: [m for m in bob.messages(channel) if f"psst {RUN}" in m["message"]], every=2)
    bob.say(channel, f"what {RUN}")
    room.message(f"what {RUN}")

    made = alice.provision("POST", "/v3/create_group/message", {
        "name": {"name": f"A private matter {RUN}"}, "participants": [user["id"]]})
    room = wait_for("the message's room", lambda: alice.rooms.get(made["mxid"]))
    room.text(f"Keep this between us {RUN}")
    portal = wait_for("the message to be sent", lambda: (room.portal_id() or "").startswith("topic:") and room.portal_id())
    detail = bob.call("GET", f"/t/{portal.split(':')[-1]}.json")
    expect(detail["archetype"] == "private_message" and detail["title"] == f"A private matter {RUN}", detail["archetype"])
    # And one that starts on the forum.
    post = bob.call("POST", "/posts.json", {"title": f"From bob to alice {RUN}", "raw": f"Something for you {RUN}",
                                           "archetype": "private_message", "target_recipients": "alice"})
    alice.room("topic", post["topic_id"]).message(f"Something for you {RUN}")


def category():
    quiet = SEED["categories"]["quiet"]
    alice.provision("PUT", f"/v3/discourse/categories/{quiet}", {"all": False})
    before = bob.call("POST", "/posts.json", {"title": f"Not for everyone {RUN} at first", "category": quiet,
                                             "raw": f"Nobody follows this category {RUN}"})
    time.sleep(6)
    host = HOST
    expect(not alice.find(f"topic:{host}:{before['topic_id']}"), "a topic of an unfollowed category got a room")
    alice.provision("PUT", f"/v3/discourse/categories/{quiet}", {"all": True})
    room = alice.room("topic", before["topic_id"])
    room.message(f"Nobody follows this category {RUN}")
    after = bob.call("POST", "/posts.json", {"title": f"Now for everyone {RUN} indeed", "category": quiet,
                                            "raw": f"A new topic in a followed category {RUN}"})
    alice.room("topic", after["topic_id"]).message(f"followed category {RUN}")
    alice.provision("PUT", f"/v3/discourse/categories/{quiet}", {"all": False})
    wait_for("its rooms to go", lambda: not alice.find(f"topic:{host}:{before['topic_id']}")
             and not alice.find(f"topic:{host}:{after['topic_id']}"), 40)
    expect(alice.find(f"topic:{host}:{TOPICS['watched']}"), "a watched topic went with the category")


def restart_bridge():
    time.sleep(61)  # let the forum's limit of requests a minute start anew
    subprocess.run([str(HERE / "matrix/matrix.sh"), "restart", str(BRIDGE_DIR)], check=True)


def muted():
    quiet, host = SEED["categories"]["quiet"], HOST
    levels = {"muted": 0, "regular": 1, "watching": 3}

    def start(what, level):
        topic = ALICE.call("POST", "/posts.json", {"title": f"Alice wrote {what} {RUN} herself", "category": quiet,
                                                   "raw": f"Alice started this one {what} {RUN}"})["topic_id"]
        ALICE.call("POST", f"/t/{topic}/notifications.json", {"notification_level": levels[level]})
        return topic

    def rooms(topic):
        return alice.find(f"topic:{host}:{topic}")

    plain, watched, linked = start("plain", "regular"), start("watched", "watching"), start("linked", "regular")
    restart_bridge()
    for topic in (plain, watched, linked):
        alice.room("topic", topic)
    bot = alice.call("POST", "/v3/createRoom", {"invite": [BOT], "is_direct": True, "preset": "trusted_private_chat"})
    path = f"/v3/rooms/{urllib.parse.quote(bot['room_id'])}"
    wait_for("the bot to join", lambda: BOT in alice.call("GET", path + "/joined_members")["joined"])
    alice.call("PUT", f"{path}/send/m.room.message/{secrets.token_hex(8)}",
               {"msgtype": "m.text", "body": f"!discourse follow {PUBLIC}/t/{linked}"})
    time.sleep(5)
    browser = Browser("alice")
    try:
        browser.call("POST", f"/category/{quiet}/notifications.json", {"notification_level": levels["muted"]})
        late = start("late", "regular")
        restart_bridge()
        wait_for("the room of the muted category to go", lambda: not rooms(plain), 60)
        time.sleep(10)
        expect(rooms(watched), "a watched topic went with its muted category")
        expect(rooms(linked), "a topic added by link went with its muted category")
        expect(not rooms(late), "a topic of a muted category got a room")
        ALICE.call("GET", f"/t/{plain}.json")  # still on the forum
    finally:
        browser.call("POST", f"/category/{quiet}/notifications.json", {"notification_level": levels["regular"]})
    restart_bridge()
    alice.room("topic", plain).message(f"Alice started this one plain {RUN}")
    alice.room("topic", late)


def restart():
    topic = TOPICS["watched"]
    room, lounge = alice.room("topic", topic), alice.room("chat", LOUNGE)
    time.sleep(61)  # let the forum's limit of requests a minute start anew
    pid = int((BRIDGE_DIR / "bridge.pid").read_text())
    subprocess.run(["kill", str(pid)], check=True)
    wait_for("the bridge to stop", lambda: subprocess.run(["kill", "-0", str(pid)], capture_output=True).returncode)
    (BRIDGE_DIR / "bridge.pid").unlink()
    for i in range(3):
        bob.post(topic, f"While you were away {RUN} number {i}")
        bob.say(LOUNGE, f"chat while away {RUN} number {i}")
    subprocess.run([str(HERE / "matrix/matrix.sh"), "restart", str(BRIDGE_DIR)], check=True)
    for i in range(3):
        room.message(f"While you were away {RUN} number {i}", 60)
        lounge.message(f"chat while away {RUN} number {i}", 60)
    time.sleep(5)
    for where, text in ((room, "While you were away"), (lounge, "chat while away")):
        order = [e["content"]["body"][-1] for e in where.seen(f"{text} {RUN}")]
        expect(order == ["0", "1", "2"], f"{text}: {order}")
    bob.post(topic, f"And live again {RUN}")
    room.message(f"live again {RUN}")


def signout():
    def keys():
        found = Browser("alice").call("GET", "/u/alice.json")["user"].get("user_api_keys") or []
        return {k["id"] for k in found if k.get("application_name") == "Matrix"}
    before = keys()
    login = alice.provision("GET", "/v3/whoami")["logins"][0]["id"]
    alice.provision("POST", f"/v3/logout/{urllib.parse.quote(login)}")
    # A key from a run that did not get this far may still be there.
    expect(len(before - keys()) == 1, f"keys before {before}, after {keys()}")
    expect(not alice.provision("GET", "/v3/whoami")["logins"], "still signed in")


TOPICS, LOUNGE = SEED["topics"], SEED["chat"]["lounge"]
SECTIONS = [signin, first_sync, history, topic_live, topic_send, reactions, files, polls, chat, reads,
            new_topic, new_message, category, muted, restart, signout]
ONLY_BY_NAME = [likes]

if __name__ == "__main__":
    ALICE, bob, carol = ForumUser("alice"), ForumUser("bob"), ForumUser("carol")
    alice = MatrixUser("alice")
    wanted = sys.argv[3:]
    if PASTE:
        server = http.server.ThreadingHTTPServer(("127.0.0.1", 8099), OldForum)
        server.daemon_threads = True
        threading.Thread(target=server.serve_forever, daemon=True).start()
    for section in SECTIONS[:-1] + ONLY_BY_NAME + SECTIONS[-1:]:
        if section.__name__ not in wanted if wanted else section in ONLY_BY_NAME:
            continue
        started = time.time()
        try:
            section()
        except Exception as err:
            failed.append(section.__name__)
            where = [f for f in traceback.extract_tb(err.__traceback__) if f.name == section.__name__]
            print(f"FAIL {section.__name__} (line {where[-1].lineno if where else '?'}): {err}")
            if section is signin:
                break
            continue
        passed.append(section.__name__)
        print(f"ok   {section.__name__} ({time.time() - started:.0f} s)")
    print(f"{len(passed)} passed, {len(failed)} failed" + (": " + ", ".join(failed) if failed else ""))
    sys.exit(bool(failed))
