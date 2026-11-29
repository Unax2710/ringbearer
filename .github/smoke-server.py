# Minimal stdio MCP server for the install smoke test: python3 is preinstalled on every runner, no network needed.
import json, sys

for line in sys.stdin:
    m = json.loads(line)
    if "id" not in m:
        continue
    res = {"protocolVersion": "2025-06-18", "capabilities": {"tools": {}}, "serverInfo": {"name": "smoke", "version": "1"}} \
        if m["method"] == "initialize" else {"tools": []} if m["method"] == "tools/list" else {}
    print(json.dumps({"jsonrpc": "2.0", "id": m["id"], "result": res}), flush=True)
