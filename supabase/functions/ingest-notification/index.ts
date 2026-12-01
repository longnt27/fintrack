import { ingestNotification } from "./handler.ts";

Deno.serve((request) => {
  const url = Deno.env.get("SUPABASE_URL");
  const keys = Deno.env.get("SUPABASE_SECRET_KEYS");
  const key = keys
    ? JSON.parse(keys).default
    : Deno.env.get("SUPABASE_SERVICE_ROLE_KEY");
  return ingestNotification(request, url, key);
});
