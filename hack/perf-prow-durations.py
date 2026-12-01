#!/usr/bin/env python3
"""Summarise Prow job wall-clock durations from the anonymous public mirror.

Usage: perf-prow-durations.py <job-name> [max-builds]

Reads pr-logs/directory/<job>/<buildID>.txt pointers (newest first), then
started.json / finished.json under the resolved build directory.
"""
import json
import statistics
import sys
import urllib.parse
import urllib.request

BUCKET = "test-platform-results-public"
API = "https://storage.googleapis.com/storage/v1/b/" + BUCKET + "/o"


def get(url):
    with urllib.request.urlopen(url, timeout=30) as r:
        return r.read()


def media(obj):
    return get(API + "/" + urllib.parse.quote(obj, safe="") + "?alt=media")


def list_builds(job):
    prefix = "pr-logs/directory/%s/" % job
    ids, token = [], None
    while True:
        url = API + "?prefix=" + urllib.parse.quote(prefix, safe="") + "&maxResults=1000"
        if token:
            url += "&pageToken=" + token
        d = json.loads(get(url))
        for i in d.get("items", []):
            n = i["name"]
            if n.endswith(".txt"):
                bid = n[len(prefix):-4]
                if bid.isdigit():  # skip the "latest-build.txt" alias
                    ids.append(bid)
        token = d.get("nextPageToken")
        if not token:
            break
    return sorted(ids, key=int, reverse=True)


def main():
    job = sys.argv[1]
    limit = int(sys.argv[2]) if len(sys.argv) > 2 else 30
    rows = []
    for bid in list_builds(job)[:limit]:
        try:
            ptr = media("pr-logs/directory/%s/%s.txt" % (job, bid)).decode().strip()
        except Exception:
            continue
        # pointer is a gs:// or https URL to the build dir
        marker = "/" + BUCKET + "/"
        base = ptr.split(marker, 1)[1] if marker in ptr else None
        if base is None and ptr.startswith("gs://"):
            base = ptr[len("gs://"):].split("/", 1)[1]
        if not base:
            continue
        base = base.rstrip("/")
        try:
            st = json.loads(media(base + "/started.json"))
            fi = json.loads(media(base + "/finished.json"))
        except Exception:
            continue
        dur = fi.get("timestamp", 0) - st.get("timestamp", 0)
        if dur > 0:
            rows.append((bid, dur, fi.get("result", "?")))

    if not rows:
        print("no data for", job)
        return
    secs = sorted(r[1] for r in rows)
    ok = [r[1] for r in rows if r[2] == "SUCCESS"]
    print("job: %s   n=%d" % (job, len(rows)))
    print("  p50 %6.1f min   p90 %6.1f min   max %6.1f min"
          % (statistics.median(secs) / 60,
             secs[int(len(secs) * 0.9) - 1] / 60,
             secs[-1] / 60))
    if ok:
        print("  SUCCESS-only p50 %6.1f min  (n=%d)" % (statistics.median(sorted(ok)) / 60, len(ok)))
    print("  results: " + ", ".join(
        "%s=%d" % (k, sum(1 for r in rows if r[2] == k))
        for k in sorted({r[2] for r in rows})))


main()
