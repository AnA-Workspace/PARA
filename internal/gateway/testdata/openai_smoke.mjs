import assert from "node:assert/strict";
import OpenAI from "openai";
import { VERSION } from "openai/version";

const [, , baseURL, apiKey] = process.argv;
const client = new OpenAI({ baseURL, apiKey, maxRetries: 0, timeout: 5000 });
assert.deepEqual((await client.models.list()).data.map(({ id }) => id), ["free/auto", "groq/alpha"]);

const request = { model: "free/auto", messages: [{ role: "user", content: "hello" }] };
const { data, response } = await client.chat.completions.create(request).withResponse();
assert.equal(response.headers.get("x-para-route"), "groq/alpha");
assert.equal(data.choices[0].message.content, "mock response");

const chunks = [];
for await (const chunk of await client.chat.completions.create({
  ...request, stream: true, stream_options: { include_usage: true },
})) {
  chunks.push(chunk);
}
assert.equal(chunks[0].choices[0].delta.content, "mock response");
assert.equal(chunks[1].choices[0].finish_reason, "stop");
assert.equal(chunks[2].usage.total_tokens, 5);

request.messages[0].content = "truncate";
let sawChunk = false;
await assert.rejects(async () => {
  for await (const chunk of await client.chat.completions.create({ ...request, stream: true })) {
    assert.equal(chunk.choices[0].delta.content, "mock response");
    sawChunk = true;
  }
}, /Upstream stream interrupted/);
assert.ok(sawChunk);
console.log(`openai-node ${VERSION}: models, chat, SSE usage, truncated SSE error`);
