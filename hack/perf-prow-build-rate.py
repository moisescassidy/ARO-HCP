#!/usr/bin/env python3
"""Build-rate for a Prow job, from build-ID snowflakes alone.

Prow build IDs are snowflakes, so the listing of pr-logs/directory/<job>/
is enough to date every build -- no per-build fetches, which makes this
cheap enough to run over months of history.

    ts = 2010-11-04T01:43:05Z + (id >> 22) ms

Usage: perf-prow-build-rate.py <job-name> [days-back]
"""
import collections
import datetime as dt
import json
import sys
import urllib.parse
import urllib.request

BUCKET = "test-platform-results-public"
API = "https://storage.googleapis.com/storage/v1/b/" + BUCKET + "/o"
EPOCH = dt.datetime(2010, 11, 4, 1, 43, 5, tzinfo=dt.timezone.utc)


def snowflake_time(bid):
    return EPOCH + dt.timedelta(milliseconds=(int(bid) >> 22))


def list_ids(job):
    prefix = "pr-logs/directory/%s/" % job
    ids, token = [], None
    while True:
        url = API + "?prefix=" + urllib.parse.quote(prefix, safe="") + "&maxResults=1000&fields=items/name,nextPageToken"
        if token:
            url += "&pageToken=" + token
        with urllib.request.urlopen(url, timeout=60) as r:
            d = json.loads(r.read())
        for i in d.get("items", []):
            n = i["name"][len(prefix):]
            if n.endswith(".txt") and n[:-4].isdigit():
                ids.append(n[:-4])
        token = d.get("nextPageToken")
        if not token:
            break
    return ids


def main():
    job = sys.argv[1]
    days = int(sys.argv[2]) if len(sys.argv) > 2 else 90
    now = dt.datetime.now(dt.timezone.utc)
    cutoff = now - dt.timedelta(days=days)

    ids = list_ids(job)
    times = [snowflake_time(b) for b in ids]
    recent = [t for t in times if t >= cutoff]

    print("job: %s" % job)
    print("  builds listed in bucket : %d" % len(times))
    if not times:
        return
    print("  oldest retained         : %s" % min(times).date())
    print("  newest                  : %s" % max(times).date())
    if not recent:
        print("  (none inside the %d-day window)" % days)
        return
    span_days = max((max(recent) - min(recent)).total_seconds() / 86400.0, 1e-9)
    print("  in last %d days          : %d builds over %.1f d" % (days, len(recent), span_days))
    print("  => %.1f builds/day, %.0f builds/month" % (len(recent) / span_days,
                                                       len(recent) / span_days * 30))
    per_day = collections.Counter(t.date() for t in recent)
    busiest = per_day.most_common(1)[0]
    print("  busiest day             : %s (%d builds)" % busiest)


main()
