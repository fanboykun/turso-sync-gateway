import { mkdtemp, rm } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join } from "node:path";
import assert from "node:assert/strict";
import { createCode, joinWith, leave, listDevices, openDatabase, removeDevice, signUp, sync } from "./direct.mjs";

const dir = await mkdtemp(join(tmpdir(), "notes-"));
const add = async (db, text) => (await db.prepare("INSERT INTO notes (id, text) VALUES (?, ?)")).run(crypto.randomUUID(), text);
const list = async (db) => (await (await db.prepare("SELECT text FROM notes ORDER BY text")).all()).map((r) => r.text);

const phone = await signUp("Phone");
const phoneDb = await openDatabase(dir, phone);
await phoneDb.exec("CREATE TABLE IF NOT EXISTS notes (id TEXT PRIMARY KEY, text TEXT NOT NULL)");
await add(phoneDb, "from the phone");
assert.equal((await sync(phoneDb, phone)).state, "synced");

const code = await createCode(phone);
console.log("code shown on the phone:", code);
const tablet = await joinWith(code, "Tablet");
const tabletDb = await openDatabase(dir, tablet);
await add(tabletDb, "from the tablet");
await sync(tabletDb, tablet);
await sync(phoneDb, phone);
console.log("phone sees:", await list(phoneDb));
assert.deepEqual(await list(phoneDb), ["from the phone", "from the tablet"]);

console.log("devices:", (await listDevices(phone)).map((d) => d.name));
await removeDevice(phone, tablet.client_id);
assert.equal((await sync(tabletDb, tablet)).state, "removed");
await assert.rejects(leave(phone), { code: "last_owner" });
console.log("the tablet was removed");

await phoneDb.close();
await tabletDb.close();
await rm(dir, { recursive: true });
