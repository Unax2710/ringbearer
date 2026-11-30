# Connects to a relay with the official Python MCP SDK: Streamable HTTP through initialize (2025-11-25) and through
# server/discover (2026-07-28), and the legacy HTTP+SSE transport. Each run: handshake, tools/list, tools/call.
# Then to a server disabled in relay.json, both ways: connected, with no tools.
# Usage: python check.py http://127.0.0.1:8810/servers/smoke http://127.0.0.1:8810/servers/off
import asyncio
import sys

from mcp import ClientSession, types
from mcp.client.sse import sse_client
from mcp.client.streamable_http import streamable_http_client

BASE, OFF = sys.argv[1], sys.argv[2]


async def run(label, transport, modern, want=("echo",)):
    async with transport as streams:
        async with ClientSession(streams[0], streams[1], client_info=types.Implementation(name="py-sdk-check", version="1")) as s:
            await (s.discover() if modern else s.initialize())
            tools = await s.list_tools()
            assert [t.name for t in tools.tools] == list(want), tools
            if want:
                r = await s.call_tool("echo", {"text": label})
                assert r.content[0].text == label, r
            print(f"python {label}: OK (protocol {s.protocol_version})")


async def main():
    await run("streamable-http initialize", streamable_http_client(BASE + "/mcp"), False)
    await run("streamable-http discover", streamable_http_client(BASE + "/mcp"), True)
    await run("legacy sse", sse_client(BASE + "/sse"), False)
    await run("disabled server initialize", streamable_http_client(OFF + "/mcp"), False, ())
    await run("disabled server discover", streamable_http_client(OFF + "/mcp"), True, ())


asyncio.run(main())
