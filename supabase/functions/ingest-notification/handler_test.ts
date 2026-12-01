import { ingestNotification } from "./handler.ts";

Deno.test("requires a device token and a durable authorized enqueue", async () => {
  function equal(actual: unknown, expected: unknown) {
    if (actual !== expected) {
      throw new Error(`Expected ${expected}, got ${actual}`);
    }
  }
  const id = "11111111-1111-4111-8111-111111111111";
  const token = "a".repeat(64);
  const make = (body: object, secret = token) =>
    new Request("https://example.test", {
      method: "POST",
      headers: {
        "Content-Type": "application/json",
        "X-Ingestion-Token": secret,
      },
      body: JSON.stringify(body),
    });
  const body = {
    channelId: id,
    body: "synthetic bank message",
    deliveryId: "m1",
  };
  const original = globalThis.fetch;
  let queued: boolean | null = null;
  let reached = false;
  globalThis.fetch = async (input, init) => {
    const request = new Request(input, init);
    const args = await request.json();
    reached = true;
    equal(
      request.url,
      "https://example.test/rest/v1/rpc/enqueue_bank_notification",
    );
    equal(request.headers.get("apikey"), "test-only-server-key");
    equal(args.p_channel, id);
    equal(
      args.p_hash,
      "ffe054fe7ae0cb6dc65c3af9b61d5209f439851db43d0ba5997337df154668eb",
    );
    equal(args.p_payload.body, body.body);
    equal(args.p_delivery, "m1");
    return queued === null
      ? new Response(null, { status: 503 })
      : Response.json(queued);
  };
  const send = (request: Request) =>
    ingestNotification(request, "https://example.test", "test-only-server-key");
  try {
    equal((await send(make(body, ""))).status, 401);
    equal(
      (await send(make({ ...body, body: "x".repeat(16_384) }))).status,
      413,
    );
    equal(reached, false);
    equal((await send(make(body))).status, 503);
    queued = false;
    equal((await send(make(body))).status, 401);
    queued = true;
    equal((await send(make(body))).status, 202);
  } finally {
    globalThis.fetch = original;
  }
});
