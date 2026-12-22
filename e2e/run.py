#!/usr/bin/env python3
"""Install a built plugin in the lab's HolyArrs, then search, download and import a real album."""
import http.cookiejar, json, os, shutil, subprocess, sys, tempfile, time, urllib.error, urllib.request

HOLY, SLSKD, KEY = "http://127.0.0.1:16262", "http://127.0.0.1:15030", "e2e-throwaway-api-key"
ARTIST = "70923a5d-d3ba-4ef7-9064-ea5f709aa076"  # Have a Nice Life on MusicBrainz
ALBUM = "Deathconsciousness"  # 2 CDs, with a "?" and a ":" in its track names
HERE = os.path.dirname(os.path.abspath(__file__))
opener = urllib.request.build_opener(urllib.request.HTTPCookieProcessor(http.cookiejar.CookieJar()))
csrf = ""


def call(method, path, body=None, base=HOLY, ok=()):
    headers = {"Content-Type": "application/json", "X-API-Key": KEY} if base == SLSKD else {
        "Content-Type": "application/json", "X-CSRF-Token": csrf}
    req = urllib.request.Request(base + path, None if body is None else json.dumps(body).encode(), headers, method=method)
    try:
        with opener.open(req, timeout=90) as r:
            data = r.read()
    except urllib.error.HTTPError as e:
        data = e.read()
        if e.code not in ok:
            sys.exit(f"{method} {path}: HTTP {e.code} {data.decode()[:500]}")
    return json.loads(data) if data else None


def wait(what, probe, seconds):
    end = time.time() + seconds
    while time.time() < end:
        if (got := probe()):
            return got
        time.sleep(2)
    sys.exit(f"timed out waiting for {what}")


def up(url):
    try:
        return opener.open(url, timeout=5).status == 200
    except OSError:  # refused, reset, or an HTTP error while starting
        return False


def docker(*args):
    return subprocess.run(["docker", "compose", *args], cwd=HERE, check=True, capture_output=True, text=True).stdout


def setup(build):
    global csrf
    who = {"name": "e2e", "password": "e2e-password-123"}
    wait("HolyArrs", lambda: up(HOLY + "/api/v1/auth/state"), 90)
    wait("slskd", lambda: up(SLSKD + "/health"), 90)
    call("POST", "/api/v1/auth/setup", who, ok=(409,))
    csrf = call("POST", "/api/v1/auth/login", who)["csrf"]
    # Forget earlier runs: the plugin answers a repeated grab with its old download, and nothing new is downloaded.
    call("POST", "/api/v1/plugins/slskd/stop", ok=(404, 409))
    docker("exec", "-T", "-u", "0", "slskd", "sh", "-c", "rm -rf /data/downloads/* /data/incomplete/*")
    for t in transfers():
        call("DELETE", f"/api/v0/transfers/downloads/e2e-peer/{t['id']}?remove=true", base=SLSKD, ok=(404,))
    if left := transfers():
        sys.exit(f"slskd still lists {len(left)} downloads of an earlier run")
    with tempfile.TemporaryDirectory() as stage:  # docker cp needs the parent folders to exist
        dev = f"{stage}/plugins/_dev/slskd"
        os.makedirs(dev)
        for f in (f"{build}/plugin", f"{build}/holyarrs-plugin.json", f"{HERE}/../icon.svg"):
            shutil.copy(f, dev)
        docker("cp", "-a", f"{stage}/plugins", "holyarrs:/config/")
        data = "holyarrs:/config/plugins/slskd/data/state.json"
        if subprocess.run(["docker", "compose", "cp", data, f"{stage}/old"], cwd=HERE, capture_output=True).returncode == 0:
            with open(f"{stage}/state.json", "w") as f:
                f.write('{"offers":{},"jobs":{}}')
            docker("cp", "-a", f"{stage}/state.json", data)
    call("PUT", "/api/v1/plugins/dev-mode", {"on": True})
    call("POST", "/api/v1/plugins/slskd/dev-install", {})
    call("PUT", "/api/v1/plugins/slskd/owner-hosts", {"hosts": ["slskd:5030"]})
    call("PUT", "/api/v1/plugins/slskd/settings", {"values": {
        "url": "http://slskd:5030", "api_key": KEY, "download_dir": "/data/downloads"}})
    call("POST", "/api/v1/plugins/slskd/start", ok=(409,))
    if not call("GET", "/api/v1/sources")["sources"]:
        call("POST", "/api/v1/library-folders", {"path": "/data/music", "kind": "music", "label": "Music"})
        call("POST", "/api/v1/downloaders", {"name": "slskd", "kind": "plugin", "url": "plugin://slskd",
             "protocol": "soulseek", "category": "music", "clear_finished": True})
        call("POST", "/api/v1/sources", {"name": "slskd", "format": "torznab", "url": "plugin://slskd", "protocol": "soulseek",
             "kinds": ["music"], "categories": {"music": [3000]}, "limits": {"timeout_ms": 55000},
             "use_for": {"feed": False, "auto_search": True, "hand_search": True}})


def album():
    """Add the artist afresh and follow the album in its two-CD pressing; return (artist title id, album id)."""
    want = {"id": ARTIST, "library_folder_id": 1, "albums": "none", "new_albums": "none"}
    added = call("POST", "/api/v1/artists", want, ok=(409,))
    if "title_id" in added:  # left by an earlier run
        call("POST", f"/api/v1/titles/{added['title_id']}/delete", {"delete_files": True, "apply": True})
        added = call("POST", "/api/v1/artists", want)
    title = added["title"]["id"]
    found = wait("the album list", lambda: [a for a in call("GET", f"/api/v1/titles/{title}/albums")["albums"] if a["name"] == ALBUM], 90)
    path = f"/api/v1/albums/{found[0]['id']}"
    call("PUT", path, {"include": True, "keep_up_to_date": True})
    cds = wait("the album's pressings", lambda: [p for p in call("GET", path)["pressings"] if p["formats"] == ["CD", "CD"]], 90)
    call("PUT", path, {"include": True, "keep_up_to_date": True, "pressing_id": cds[0]["id"]})
    return title, found[0]["id"]


def transfers():
    found = call("GET", "/api/v0/transfers/downloads/e2e-peer", base=SLSKD, ok=(404,))
    return [f for d in (found if isinstance(found, dict) else {}).get("directories", []) for f in d["files"]]


def queue_outside_batch():
    """Download all but one file of disc 2 in slskd itself, as another app would."""
    peer = call("GET", "/api/v0/users/e2e-peer/browse", base=SLSKD)
    disc = next(d for d in peer["directories"] if d["name"].endswith("CD2"))
    files = [{"filename": disc["name"] + "\\" + f["filename"].split("\\")[-1], "size": f["size"]} for f in disc["files"]]
    call("POST", "/api/v0/transfers/downloads/e2e-peer", files[1:], base=SLSKD)


def restart_slskd():
    def halfway():
        states = [f["state"] for f in transfers()]
        return any("InProgress" in s for s in states) and any("Succeeded" in s for s in states)
    wait("a half-finished download", halfway, 60)
    docker("restart", "slskd")


def main():
    if len(sys.argv) not in (2, 3) or sys.argv[2:] not in ([], ["restart"], ["loose"]):
        sys.exit("usage: run.py <folder with plugin and holyarrs-plugin.json> [restart|loose]")
    mode = sys.argv[2] if len(sys.argv) == 3 else ""
    setup(sys.argv[1])
    title, album_id = album()
    checks = []

    def check(name, ok, detail):
        checks.append(ok)
        print("PASS" if ok else "FAIL", name, "-", detail, flush=True)

    job = call("POST", f"/api/v1/titles/{title}/search", {"album_id": album_id, "choose": False})["job_ids"][0]
    wait("the search", lambda: call("GET", f"/api/v1/jobs/{job}")["State"] not in ("queued", "waiting", "running"), 90)
    offers = [r for r in call("GET", f"/api/v1/titles/{title}/releases")["releases"] if r["job_id"] == job]
    names = sorted(r["name"] for r in offers)
    check("V0 folder offered", any("V0" in n for n in names), names)
    check("mixed folder gives one offer per format", sum("mixed" in n for n in names) == 2, names)
    disc = next(r for r in offers if "V0" not in r["name"] and "mixed" not in r["name"])
    count = [r["text"] for r in disc["reasons"] if r["code"] == "match.track_count" and r["effect"] == "fail"]
    check("two-disc album offered whole", not count, count or disc["name"])

    if mode == "loose":
        queue_outside_batch()
    call("POST", f"/api/v1/releases/{disc['id']}/choose", {"force": True})
    if mode == "restart":
        restart_slskd()

    def outcome():
        d = next((d for d in call("GET", "/api/v1/downloads")["downloads"] if d["ReleaseID"] == disc["id"]), {})
        have = call("GET", f"/api/v1/albums/{album_id}")["album"]["in_library"]
        failed = d.get("State") == "failed"
        return (have, d) if have == 13 or failed else None

    have, d = wait("the import", outcome, 300)
    check("album downloaded and imported", have == 13, f"{have} of 13 tracks; download {d.get('State')}: {d.get('StateReason')}")
    ours = [f for f in transfers() if f.get("batchId") and "Succeeded" in f["state"]]
    names = {f["filename"] for f in ours}
    check("every file downloaded by the plugin in this run", len(names) == 13, f"{len(names)} of 13 files")
    if mode:  # one batch per disc, and one more for the files slskd downloaded outside them
        batches = {f["batchId"] for f in ours}
        check("lost files retried in the album folder", len(batches) > 2, f"{len(batches)} batches")
    sys.exit(0 if all(checks) else 1)


if __name__ == "__main__":
    main()
