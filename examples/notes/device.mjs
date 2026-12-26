// The part that runs on a user's device.
import { connect } from "@tursodatabase/sync";

const gateway = process.env.GATEWAY_URL ?? "http://127.0.0.1:8080";

// credentials come from your backend. Keep them in the platform's secure storage.
export async function openNotes(path, credentials) {
  const db = await connect({ path, url: gateway + credentials.sync_path, authToken: credentials.token });
  await db.exec("CREATE TABLE IF NOT EXISTS notes (id TEXT PRIMARY KEY, text TEXT NOT NULL)");
  return db;
}

// Random IDs, because two offline devices would both pick the same next number.
export async function addNote(db, text) {
  const insert = await db.prepare("INSERT INTO notes (id, text) VALUES (?, ?)");
  await insert.run(crypto.randomUUID(), text);
}

export async function listNotes(db) {
  const select = await db.prepare("SELECT text FROM notes ORDER BY text");
  return (await select.all()).map((row) => row.text);
}

// Call this on start, on reconnect and every so often. Reads and writes use the
// local file, so the app keeps working if it fails.
export async function sync(db) {
  await db.push();
  await db.pull();
}
