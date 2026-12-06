#!/usr/bin/env python3
"""Tiny fake of the CloudBolt REST API subset used by the cloudbolt-* recipes (selftest only).

One-shot CLI used by fake-curl (state kept in $MOCK_STATE): mock-cloudbolt.py METHOD URL [BODY]
"""
import json
import re
import sys
import os
from urllib.parse import urlparse, parse_qs

servers = {}
orders = {}
polls = {}
counter = {"srv": 0, "ord": 0}


def srv_json(s):
    d = dict(s)
    d["_links"] = {"self": {"href": "/api/v2/servers/%s/" % s["id"]},
                   "environment": {"href": "/api/v2/environments/ENV-1/"},
                   "group": {"href": "/api/v2/groups/GRP-1/"}}
    return d


def advance(oid):
    o = orders[oid]
    if o["status"] != "ACTIVE":
        return
    polls[oid] = polls.get(oid, 0) + 1
    if polls[oid] < 2:
        return
    o["status"] = "SUCCESS"
    items = o["body"]["items"]
    if "deploy-items" in items:
        args = items["deploy-items"][0]["blueprint-items-arguments"]
        params = list(args.values())[0]["parameters"]
        counter["srv"] += 1
        sid = "SVR-%d" % counter["srv"]
        servers[sid] = {"id": sid, "hostname": params["hostname"], "status": "ACTIVE",
                        "ip": "10.1.2.%d" % counter["srv"], "cpu_cnt": int(params.get("cpu-cnt", 1)),
                        "mem_size": int(params.get("mem-size", 1)), "disk_size": int(params.get("disk-size", 10)),
                        "parameters": params}
    if "decom-items" in items:
        for href in items["decom-items"][0]["servers"]:
            servers[href.strip("/").split("/")[-1]]["status"] = "HISTORICAL"


def order_json(oid):
    advance(oid)
    o = orders[oid]
    return {"id": oid, "status": o["status"], "body": o["body"],
            "_links": {"self": {"href": "/api/v2/orders/%s/" % oid}}}



STATE = os.environ.get("MOCK_STATE", "/tmp/mock-cloudbolt.json")


def handle(method, url, body):
    u = urlparse(url)
    q = parse_qs(u.query)
    p = u.path
    if method == "POST":
        body = json.loads(body or "{}")
        if p == "/api/v2/api-token-auth/":
            return 200, {"token": "t"}
        if p == "/api/v2/orders/":
            counter["ord"] += 1
            oid = "ORD-%d" % counter["ord"]
            orders[oid] = {"status": "ACTIVE", "body": body}
            open(STATE + ".log", "a").write("ORDER %s %s\n" % (oid, json.dumps(body)))
            return 201, order_json(oid) | {"status": "ACTIVE"}
        return 404, {}
    if p == "/api/v2/servers/":
        host = q.get("filter", [""])[0].split(":", 1)[1]
        return 200, {"_embedded": {"servers": [srv_json(s) for s in servers.values() if s["hostname"] == host]}}
    m = re.fullmatch(r"/api/v2/servers/(SVR-\d+)/", p)
    if m:
        return (200, srv_json(servers[m.group(1)])) if m.group(1) in servers else (404, {})
    if p == "/api/v2/orders/":
        st = q.get("filter", [""])[0].split(":", 1)[1]
        return 200, {"_embedded": {"orders": [order_json(i) for i, o in list(orders.items()) if o["status"] == st]}}
    m = re.fullmatch(r"/api/v2/orders/(ORD-\d+)/", p)
    if m and m.group(1) in orders:
        return 200, order_json(m.group(1))
    return 404, {}


if __name__ == "__main__":
    if os.path.exists(STATE):
        st = json.load(open(STATE))
        servers.update(st["servers"]); orders.update(st["orders"]); polls.update(st["polls"]); counter.update(st["counter"])
    code, obj = handle(sys.argv[1], sys.argv[2], sys.argv[3] if len(sys.argv) > 3 else "")
    json.dump({"servers": servers, "orders": orders, "polls": polls, "counter": counter}, open(STATE, "w"))
    print(json.dumps(obj))
    sys.exit(0 if code < 400 else 22)
