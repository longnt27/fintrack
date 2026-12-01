const limit = 16 * 1024;

export async function ingestNotification(
  request: Request,
  url?: string,
  key?: string,
): Promise<Response> {
  if (request.method !== "POST") {
    return new Response(null, { status: 405, headers: { Allow: "POST" } });
  }
  const token = request.headers.get("X-Ingestion-Token") ?? "";
  if (!/^[a-f0-9]{64}$/.test(token)) {
    return Response.json({ error: "Unauthorized" }, { status: 401 });
  }
  if (
    request.headers.get("Content-Type")?.split(";")[0].trim()
      .toLowerCase() !== "application/json"
  ) {
    return Response.json({ error: "Expected JSON" }, { status: 415 });
  }
  const reader = request.body?.getReader();
  if (!reader) return Response.json({ error: "Missing body" }, { status: 400 });
  const buffer = new Uint8Array(limit);
  let length = 0;
  let value;
  try {
    while (true) {
      const chunk = await reader.read();
      if (chunk.done) break;
      if (length + chunk.value.length > limit) {
        void reader.cancel().catch(() => {});
        return Response.json({ error: "Payload too large" }, { status: 413 });
      }
      buffer.set(chunk.value, length);
      length += chunk.value.length;
    }
    value = JSON.parse(
      new TextDecoder("utf-8", { fatal: true }).decode(
        buffer.subarray(0, length),
      ),
    );
  } catch {
    return Response.json({ error: "Invalid JSON" }, { status: 400 });
  }
  if (
    !value || Array.isArray(value) || typeof value !== "object" ||
    typeof value.channelId !== "string" ||
    !/^[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12}$/.test(value.channelId) ||
    typeof value.deliveryId !== "string" ||
    !/^[A-Za-z0-9._:-]{1,128}$/.test(value.deliveryId) ||
    (value.test !== undefined && typeof value.test !== "boolean") ||
    (!value.test &&
      (typeof value.body !== "string" || !value.body.trim()))
  ) {
    return Response.json({ error: "Invalid notification" }, { status: 400 });
  }
  if (!url || !key) {
    return Response.json({ error: "Inbox unavailable" }, { status: 503 });
  }

  const hash = await crypto.subtle.digest(
    "SHA-256",
    new TextEncoder().encode(token),
  );
  try {
    const result = await fetch(url + "/rest/v1/rpc/enqueue_bank_notification", {
      method: "POST",
      headers: { "Content-Type": "application/json", apikey: key },
      body: JSON.stringify({
        p_hash: Array.from(
          new Uint8Array(hash),
          (n) => n.toString(16).padStart(2, "0"),
        ).join(""),
        p_channel: value.channelId,
        p_delivery: value.deliveryId,
        p_payload: value,
        p_test: value.test === true,
      }),
      redirect: "error",
      signal: AbortSignal.timeout(8000),
    });
    if (result.ok) {
      if (await result.json() === true) {
        return Response.json({ queued: true }, { status: 202 });
      }
      return Response.json({ error: "Unauthorized" }, { status: 401 });
    }
  } catch {
    // Neither notification data nor upstream errors belong in logs.
  }
  return Response.json({ error: "Inbox unavailable" }, { status: 503 });
}
