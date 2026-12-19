import assert from "node:assert/strict";
import fs from "node:fs/promises";
import path from "node:path";
import { pathToFileURL } from "node:url";

const [pluginPath, workspace, nested] = process.argv.slice(2);
const pluginDir = path.dirname(pluginPath);
await fs.writeFile(path.join(pluginDir, "package.json"), JSON.stringify({ type: "module" }));
const sdk = path.join(pluginDir, "node_modules", "@opencode", "plugin");
await fs.mkdir(sdk, { recursive: true });
await fs.writeFile(path.join(sdk, "package.json"), JSON.stringify({ type: "module", exports: "./index.js" }));
await fs.writeFile(path.join(sdk, "index.js"), "export const Plugin = { define: value => value };");
const renamed = path.join(pluginDir, "external.mjs");
await fs.copyFile(pluginPath, renamed);
const plugin = await import(pathToFileURL(renamed));
const handlers = new Map();
const dispose = await plugin.default.setup({
  location: { directory: workspace },
  session: {
    get: async ({ sessionID }) => ({ id: sessionID, location: { directory: nested } }),
    hook: async (name, handler) => {
      handlers.set(name, handler);
      return { dispose: async () => handlers.delete(name) };
    }
  }
});
const capabilities = globalThis[Symbol.for("kata.opencode.capabilities.v1")];
assert.deepEqual(capabilities(nested), { contract: true, attention: false });
assert.deepEqual(capabilities(workspace + "-other"), { contract: false, attention: false });
assert.throws(() => capabilities("relative"));
const system = [];
await handlers.get("context")({ sessionID: "nested-session", system });
assert.equal(system.length, 1);
assert.ok(system[0].text.includes("<kata_contract>\nworkspace contract\nsession: " + nested + "\n</kata_contract>"), system[0].text);
assert.doesNotMatch(system[0].text, /nested decoy/);
await dispose();
assert.deepEqual(capabilities(nested), { contract: false, attention: false });
console.log("project workspace: " + workspace);
