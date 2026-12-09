# Minimal stdio MCP server for the CI smoke and SDK tests: python3 is preinstalled on every runner, no network needed.
# One tool, echo, so SDK clients can list and call a valid tool. Read-only: CI calls it with indented JSON holding an
# empty field, which the relay measures for compact and dropEmpty, and with a text over spillBytes, which it measures for
# spill (the dashboard's Gains view).
import json, sys

ECHO = {"name": "echo", "description": "Returns its text", "inputSchema": {"type": "object", "properties": {"text": {"type": "string"}}},
        "annotations": {"readOnlyHint": True}}

for line in sys.stdin:
    m = json.loads(line)
    if "id" not in m:
        continue
    method = m.get("method")
    if method == "initialize":
        res = {"protocolVersion": "2025-06-18", "capabilities": {"tools": {}}, "serverInfo": {"name": "smoke", "version": "1"}}
    elif method == "tools/list":
        res = {"tools": [ECHO]}
    elif method == "tools/call":
        res = {"content": [{"type": "text", "text": str(m.get("params", {}).get("arguments", {}).get("text", ""))}]}
    elif method == "ping":
        res = {}
    else:
        print(json.dumps({"jsonrpc": "2.0", "id": m["id"], "error": {"code": -32601, "message": "unknown method"}}), flush=True)
        continue
    print(json.dumps({"jsonrpc": "2.0", "id": m["id"], "result": res}), flush=True)
