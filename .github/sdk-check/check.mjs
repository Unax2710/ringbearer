// Connects to a relay with the official TypeScript MCP SDK, over Streamable HTTP and the legacy HTTP+SSE transport:
// initialize, tools/list, tools/call. Usage: node check.mjs http://127.0.0.1:8810/servers/smoke
import assert from 'node:assert/strict';
import { Client } from '@modelcontextprotocol/sdk/client/index.js';
import { SSEClientTransport } from '@modelcontextprotocol/sdk/client/sse.js';
import { StreamableHTTPClientTransport } from '@modelcontextprotocol/sdk/client/streamableHttp.js';

const base = process.argv[2];
for (const [label, transport] of [
  ['streamable-http', new StreamableHTTPClientTransport(new URL(base + '/mcp'))],
  ['legacy sse', new SSEClientTransport(new URL(base + '/sse'))],
]) {
  const client = new Client({ name: 'ts-sdk-check', version: '1' });
  await client.connect(transport);
  const { tools } = await client.listTools();
  assert.deepEqual(tools.map(t => t.name), ['echo']);
  const r = await client.callTool({ name: 'echo', arguments: { text: label } });
  assert.equal(r.content[0].text, label);
  console.log(`typescript ${label}: OK (protocol ${transport.protocolVersion ?? 'n/a'})`);
  await client.close();
}
