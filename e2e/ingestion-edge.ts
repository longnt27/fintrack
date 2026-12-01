import { ingestNotification } from "../supabase/functions/ingest-notification/handler.ts";

Deno.serve({ hostname: "127.0.0.1", port: 54321 }, (request) => {
  if (new URL(request.url).pathname !== "/functions/v1/ingest-notification") {
    return new Response(null, { status: 404 });
  }
  return ingestNotification(
    request,
    "http://127.0.0.1:8089",
    "private-ingestion-browser-key",
  );
});
