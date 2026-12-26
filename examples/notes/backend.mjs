// The part that belongs in your app's server. It holds the gateway's admin
// token, so it must never run on a user's device.

const gateway = process.env.GATEWAY_URL ?? "http://127.0.0.1:8080";
const adminToken = process.env.GATEWAY_ADMIN_TOKEN;

async function call(method, path, body, token) {
  const headers = { "Content-Type": "application/json" };
  if (token) headers.Authorization = `Bearer ${token}`;
  const res = await fetch(gateway + path, { method, headers, body: JSON.stringify(body) });
  const text = await res.text();
  const data = text ? JSON.parse(text) : null;
  if (!res.ok) {
    throw Object.assign(new Error(`gateway: ${data.error.message}`), { status: res.status, code: data.error.code });
  }
  return data;
}

// Call this after your app has authenticated the user. It returns credentials
// for one device: { token, sync_path, client_id, role, ... }.
//
// tenant is your own ID for whoever owns the data: a user, team or workspace.
// It may hold a-z, 0-9, "-" and "_", so a lower-case UUID works.
export async function connectDevice(tenant, deviceName, role = "member") {
  try {
    await call("POST", "/v1/admin/tenants", { name: tenant }, adminToken);
  } catch (err) {
    if (err.code !== "tenant_exists") throw err;
  }
  return call("POST", `/v1/tenants/${tenant}/clients`, { name: deviceName, role }, adminToken);
}

// Call this when a user signs out a device or loses it.
export function disconnectDevice(tenant, clientId) {
  return call("DELETE", `/v1/tenants/${tenant}/clients/${clientId}`, undefined, adminToken);
}
