import { mkdtemp, rm } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join } from "node:path";
import assert from "node:assert/strict";
import { connectDevice, disconnectDevice } from "./backend.mjs";
import { addNote, listNotes, openNotes, sync } from "./device.mjs";

const dir = await mkdtemp(join(tmpdir(), "notes-"));
const team = `team-${crypto.randomUUID()}`;

const phone = await openNotes(join(dir, "phone.db"), await connectDevice(team, "Phone"));
await addNote(phone, "written on the phone");
await sync(phone);

const laptopCredentials = await connectDevice(team, "Laptop");
const laptop = await openNotes(join(dir, "laptop.db"), laptopCredentials);
await addNote(laptop, "written on the laptop");
await sync(laptop);
await sync(phone);

console.log("phone: ", await listNotes(phone));
console.log("laptop:", await listNotes(laptop));
assert.deepEqual(await listNotes(phone), ["written on the laptop", "written on the phone"]);
assert.deepEqual(await listNotes(laptop), await listNotes(phone));

await disconnectDevice(team, laptopCredentials.client_id);
await addNote(laptop, "after the laptop was disconnected");
await assert.rejects(sync(laptop), /401/);
console.log("the disconnected laptop can no longer sync");

await phone.close();
await laptop.close();
await rm(dir, { recursive: true });
