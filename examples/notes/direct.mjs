// For apps without a backend: everything runs on the user's device.
import { connect } from "@tursodatabase/sync";
import { join } from "node:path";

const gateway = process.env.GATEWAY_URL ?? "http://127.0.0.1:8080";

async function call(method, path, { token, body } = {}) {
  const headers = { "Content-Type": "application/json" };
  if (token) headers.Authorization = `Bearer ${token}`;
  const res = await fetch(gateway + path, { method, headers, body: body && JSON.stringify(body) });
  if (res.status === 204) return null;
  // Throws if the answer is not JSON: then it is not from the gateway, but from
  // a proxy or a Wi-Fi login page.
  const data = await res.json();
  if (!res.ok) throw Object.assign(new Error(data.error?.message), { code: data.error?.code });
  return data;
}

// The first device. Keep the returned credentials in secure storage.
export const signUp = (deviceName) => call("POST", "/v1/signup", { body: { client_name: deviceName } });

// On the owner's device: a 6-digit code to show, valid for 10 minutes.
export async function createCode({ tenant, token }) {
  const { code } = await call("POST", `/v1/tenants/${tenant}/invites`, { token, body: { short: true } });
  return code;
}

// On the new device, with the code its user typed.
export const joinWith = (code, deviceName) => call("POST", "/v1/join", { body: { code, client_name: deviceName } });

export async function listDevices({ tenant, token }) {
  return (await call("GET", `/v1/tenants/${tenant}/clients`, { token })).clients;
}

export const removeDevice = ({ tenant, token }, id) => call("DELETE", `/v1/tenants/${tenant}/clients/${id}`, { token });

export const leave = ({ token }) => call("DELETE", "/v1/me", { token });

// A new generation is a different database, so it gets its own file.
export function openDatabase(dir, credentials) {
  return connect({
    path: join(dir, `${credentials.client_id}-${credentials.generation}.db`),
    url: gateway + credentials.sync_path,
    authToken: credentials.token,
  });
}

// Exchanges changes and says how it went:
//   synced    all changes are exchanged
//   offline   try again later; the app keeps working on the local file
//   removed   this device was removed: stop syncing
//   replaced  a backup was restored: open the database again with the
//             credentials returned here
//   failed    the gateway is fine, so it is the data; see error
export async function sync(db, credentials) {
  try {
    await db.push();
    await db.pull();
    return { state: "synced" };
  } catch (error) {
    // The SDK's error is only text, so ask the gateway what is wrong.
    try {
      const now = await call("GET", "/v1/me", { token: credentials.token });
      if (now.generation === credentials.generation) return { state: "failed", error };
      return { state: "replaced", credentials: { ...credentials, ...now } };
    } catch (reason) {
      return { state: reason.code === "unauthorized" ? "removed" : "offline", error };
    }
  }
}
