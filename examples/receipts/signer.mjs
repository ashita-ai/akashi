// Disposable signer for scripts/demo_receipts.py. This process owns one
// ephemeral key and automatically signs one synthetic exercise. Real signers
// must independently inspect the inputs and authorize the action.
import { generateKeyPairSync, sign } from "node:crypto";
import { readFileSync } from "node:fs";

const { publicKey, privateKey } = generateKeyPairSync("ed25519");
const raw = Buffer.from(publicKey.export({format: "jwk"}).x, "base64url");
process.stdout.write(raw.toString("base64") + "\n");
const message = readFileSync(0);
const prefix = Buffer.from(`akashi/action/v1/${process.argv[2]}\n`);
if (!message.subarray(0, prefix.length).equals(prefix)) {
  throw new Error("Wrong role");
}
process.stdout.write(sign(null, message, privateKey));
