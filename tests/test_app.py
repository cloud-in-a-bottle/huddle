import time
from typing import Any

import httpx
from openhost_test_harness import OpenhostStack
from playwright.sync_api import Browser
from playwright.sync_api import Page
from playwright.sync_api import expect


def create_room(stack: OpenhostStack, name: str, auto_record: bool = False) -> dict[str, Any]:
    r = stack.owner_session.post(f"{stack.url}/api/rooms", json={"name": name, "auto_record": auto_record})
    assert r.status_code == 201, r.text
    room: dict[str, Any] = r.json()
    return room


def test_health(stack: OpenhostStack) -> None:
    r = httpx.get(f"{stack.app_url}/health")
    assert r.status_code == 200
    assert r.json() == {"status": "ok"}


def test_dashboard_and_api_are_owner_only(stack: OpenhostStack) -> None:
    # Through the router, anonymous requests to private paths are bounced to login.
    r = httpx.get(f"{stack.url}/", follow_redirects=False)
    assert r.status_code in (302, 303, 307, 401, 403), r.status_code
    r = httpx.post(f"{stack.url}/api/rooms", json={"name": "x"}, follow_redirects=False)
    assert r.status_code != 201
    # The app also checks the router's owner header itself.
    assert httpx.get(f"{stack.app_url}/api/rooms").status_code == 403
    # The owner gets the dashboard.
    r = stack.owner_session.get(f"{stack.url}/")
    assert r.status_code == 200
    assert "Create room" in r.text
    r = stack.owner_session.get(f"{stack.url}/recordings")
    assert r.status_code == 200
    assert "recordings.js" in r.text
    assert httpx.get(f"{stack.url}/recordings", follow_redirects=False).status_code in (302, 303, 307, 401, 403)


def test_guest_link_flow(stack: OpenhostStack) -> None:
    room = create_room(stack, "Link test")
    url = f"{stack.url}/api/guest/join"

    # Anonymous guests can preview and join with the secret.
    r = httpx.post(url, json={"secret": room["secret"]})
    assert r.status_code == 200
    assert r.json()["room_name"] == "Link test"
    assert r.json()["token"] == ""
    r = httpx.post(url, json={"secret": room["secret"], "name": "Ada"})
    assert r.status_code == 200
    assert r.json()["token"]
    assert r.json()["is_host"] is False

    # The owner joins as host.
    r = stack.owner_session.post(url, json={"secret": room["secret"], "name": "Owner"})
    assert r.json()["is_host"] is True

    # Wrong and rotated secrets are refused.
    assert httpx.post(url, json={"secret": "nope", "name": "Eve"}).status_code == 404
    rotated = stack.owner_session.post(f"{stack.url}/api/rooms/{room['id']}/rotate-link").json()
    assert rotated["secret"] != room["secret"]
    assert httpx.post(url, json={"secret": room["secret"], "name": "Ada"}).status_code == 404
    assert httpx.post(url, json={"secret": rotated["secret"], "name": "Ada"}).status_code == 200

    # The join page itself is public.
    assert httpx.get(f"{stack.url}/j/{rotated['secret']}").status_code == 200


def join(page: Page, link: str, name: str) -> None:
    page.goto(link)
    expect(page.locator("#join-btn")).to_be_enabled(timeout=15_000)
    page.fill("#name", name)
    page.click("#join-btn")
    expect(page.locator("#call")).to_be_visible(timeout=20_000)


def playing_videos(page: Page) -> int:
    count: int = page.evaluate(
        "[...document.querySelectorAll('.tile video')].filter(v => !v.hidden && v.videoWidth > 0 && !v.paused).length"
    )
    return count


def wait_for(cond: Any, timeout: float, what: str) -> Any:
    deadline = time.monotonic() + timeout
    last = None
    while time.monotonic() < deadline:
        last = cond()
        if last:
            return last
        time.sleep(0.5)
    raise AssertionError(f"timed out waiting for {what} (last: {last!r})")


def test_call_and_recording(stack: OpenhostStack, browser: Browser) -> None:
    room = create_room(stack, "Call test")
    link = f"{stack.url}/j/{room['secret']}"

    alice = browser.new_context().new_page()
    bob = browser.new_context().new_page()
    join(alice, link, "Alice")
    join(bob, link, "Bob")

    # Media flows both ways over the WebRTC port: each sees their own and the other's video.
    wait_for(lambda: playing_videos(alice) == 2, 30, "alice to see two videos")
    wait_for(lambda: playing_videos(bob) == 2, 30, "bob to see two videos")

    r = stack.owner_session.post(f"{stack.url}/api/rooms/{room['id']}/recording", json={"on": True})
    assert r.status_code == 200, r.text
    rec_id = r.json()["recording_id"]

    # Everyone in the call is shown that it is being recorded.
    expect(alice.locator("#rec-badge")).to_be_visible(timeout=10_000)
    expect(bob.locator("#rec-badge")).to_be_visible(timeout=10_000)

    def recording() -> dict[str, Any]:
        recs = stack.owner_session.get(f"{stack.url}/api/recordings").json()
        rec: dict[str, Any] = next(r for r in recs if r["id"] == rec_id)
        return rec

    # Two participants x (camera + microphone) = four track files, all receiving data.
    def four_growing_tracks() -> bool:
        rec = recording()
        tracks = rec["manifest"]["tracks"] if rec["manifest"] else []
        return len(tracks) == 4 and all(rec["sizes"].get(t["file"], 0) > 20_000 for t in tracks)

    wait_for(four_growing_tracks, 40, "four recorded tracks")
    time.sleep(3)

    r = stack.owner_session.post(f"{stack.url}/api/rooms/{room['id']}/recording", json={"on": False})
    assert r.status_code == 200
    expect(alice.locator("#rec-badge")).to_be_hidden(timeout=10_000)

    rec = recording()
    assert rec["ended_at"] is not None
    assert not rec["active"]
    tracks = rec["manifest"]["tracks"]
    assert sorted((t["participant_name"], t["source"]) for t in tracks) == [
        ("Alice", "camera"),
        ("Alice", "microphone"),
        ("Bob", "camera"),
        ("Bob", "microphone"),
    ]
    for t in tracks:
        assert not t.get("error"), t
        assert t["duration_ms"] > 3000, t
        assert t["codec"] in ("video/vp8", "audio/opus"), t
        f = stack.owner_session.get(f"{stack.url}/recordings/{rec_id}/files/{t['file']}")
        assert f.status_code == 200
        assert f.content[:4] == b"\x1a\x45\xdf\xa3", "not a WebM/EBML file"
        if t["kind"] == "video":
            assert t["width"] > 0 and t["height"] > 0, t

    # The owner's viewer API lists every playable track on one timeline.
    view = stack.owner_session.get(f"{stack.url}/api/recordings/{rec_id}/view").json()
    assert len(view["tracks"]) == 4
    assert view["duration_ms"] >= max(t["offset_ms"] + t["duration_ms"] for t in view["tracks"])
    assert httpx.get(f"{stack.url}/api/recordings/{rec_id}/view", follow_redirects=False).status_code != 200

    # Files are owner-only.
    assert httpx.get(f"{stack.url}/recordings/{rec_id}/files/manifest.json", follow_redirects=False).status_code != 200

    # Leaving updates the other side.
    alice.click("#btn-leave")
    expect(alice.locator("#ended")).to_be_visible()
    wait_for(lambda: playing_videos(bob) == 1, 20, "bob to see alice leave")


def media_state(page: Page) -> Any:
    """Each media element's playback state, for failure messages."""
    return page.evaluate(
        """[...document.querySelectorAll('video, audio')].map(m => ({
            src: m.src.split('/').pop(), hidden: m.hidden, paused: m.paused, t: m.currentTime.toFixed(2),
            ready: m.readyState, net: m.networkState, err: m.error && m.error.message, dur: m.duration,
        }))"""
    )


def send_chat(page: Page, text: str) -> None:
    if page.locator("#chat").is_hidden():
        page.click("#btn-chat")
    page.fill("#chat-input", text)
    page.press("#chat-input", "Enter")


def test_recording_viewer_chat_and_share_link(stack: OpenhostStack, browser: Browser) -> None:
    room = create_room(stack, "Viewer test")
    link = f"{stack.url}/j/{room['secret']}"
    alice = browser.new_context().new_page()
    join(alice, link, "Alice")
    wait_for(lambda: playing_videos(alice) == 1, 30, "alice's own video")

    rec_id = stack.owner_session.post(f"{stack.url}/api/rooms/{room['id']}/recording", json={"on": True}).json()[
        "recording_id"
    ]
    time.sleep(2)
    send_chat(alice, "hello from alice")
    expect(alice.locator("#messages")).to_contain_text("hello from alice")

    # Bob joins late and still sees what was said before he arrived.
    bob = browser.new_context().new_page()
    join(bob, link, "Bob")
    bob.click("#btn-chat")
    expect(bob.locator("#messages")).to_contain_text("hello from alice")
    # Replies are relayed live.
    send_chat(bob, "hi alice")
    expect(alice.locator("#messages")).to_contain_text("hi alice")
    expect(alice.locator("#messages .msg")).to_have_count(2)  # no duplicates of her own message

    time.sleep(4)
    stack.owner_session.post(f"{stack.url}/api/rooms/{room['id']}/recording", json={"on": False})
    alice.click("#btn-leave")
    bob.click("#btn-leave")

    # Chat needs the chat token handed out at join; the LiveKit join token is not accepted for it.
    assert httpx.get(f"{stack.url}/api/guest/chat").status_code == 401
    join_token = httpx.post(f"{stack.url}/api/guest/join", json={"secret": room["secret"], "name": "Eve"}).json()[
        "token"
    ]
    assert httpx.get(f"{stack.url}/api/guest/chat", headers={"X-Huddle-Chat-Token": join_token}).status_code == 401

    secret = stack.owner_session.post(f"{stack.url}/api/recordings/{rec_id}/share").json()["share_secret"]
    assert secret
    # Sharing again keeps the same link.
    assert stack.owner_session.post(f"{stack.url}/api/recordings/{rec_id}/share").json()["share_secret"] == secret

    # Anyone with the link can load the track list and the media, but not the manifest.
    view = httpx.get(f"{stack.url}/api/shared/{secret}").json()
    assert {t["source"] for t in view["tracks"]} == {"camera", "microphone"}
    assert [(c["name"], c["text"]) for c in view["chat"]] == [("Alice", "hello from alice"), ("Bob", "hi alice")]
    assert 0 < view["chat"][0]["offset_ms"] < view["chat"][1]["offset_ms"]
    assert "download_url" not in view
    for t in view["tracks"]:
        r = httpx.get(f"{stack.url}{t['url']}", headers={"Range": "bytes=0-3"})
        assert r.status_code == 206 and r.content == b"\x1a\x45\xdf\xa3"
    assert httpx.get(f"{stack.url}/r/{secret}/files/manifest.json").status_code == 404
    assert httpx.get(f"{stack.url}/r/{secret}/files/chat.json").status_code == 404

    # The viewer plays it back in an anonymous browser, and the files are seekable.
    viewer = browser.new_context().new_page()
    viewer.goto(f"{stack.url}/r/{secret}")
    expect(viewer.locator("#title")).to_have_text("Viewer test")
    viewer.click("#play")
    try:
        wait_for(
            lambda: viewer.evaluate(
                "[...document.querySelectorAll('video')].some(v => !v.hidden && v.currentTime > 1)"
            ),
            20,
            "playback to advance",
        )
    except AssertionError as e:
        raise AssertionError(f"{e}; media: {media_state(viewer)}; clock: {viewer.inner_text('#time')}") from None
    duration = viewer.evaluate("Math.max(...[...document.querySelectorAll('video')].map(v => v.duration))")
    assert 4 < duration < 60, f"video duration {duration} (a missing Duration element shows as Infinity or ~0)"
    viewer.evaluate(
        "s => { const el = document.getElementById('seek'); el.value = '800'; el.dispatchEvent(new Event('change')); }",
        None,
    )
    wait_for(
        lambda: viewer.evaluate(
            "[...document.querySelectorAll('video')].some(v => !v.hidden && v.currentTime > v.duration * 0.6)"
        ),
        20,
        "seek to land near the end",
    )

    # Chat replays alongside: by 80% of the way through, both messages are shown.
    expect(viewer.locator("#messages .msg")).to_have_count(2)

    # Revoking the link cuts it off.
    assert stack.owner_session.delete(f"{stack.url}/api/recordings/{rec_id}/share").status_code == 204
    assert httpx.get(f"{stack.url}/api/shared/{secret}").status_code == 404
    assert httpx.get(f"{stack.url}{view['tracks'][0]['url']}").status_code == 404
