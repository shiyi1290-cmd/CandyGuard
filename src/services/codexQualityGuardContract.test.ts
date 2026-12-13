import assert from "node:assert/strict";
import fs from "node:fs";
import path from "node:path";
import { test } from "node:test";
import { fileURLToPath } from "node:url";

const here = path.dirname(fileURLToPath(import.meta.url));
const repoRoot = path.resolve(here, "..", "..");

function readRepoFile(relativePath: string): string {
  return fs.readFileSync(path.join(repoRoot, relativePath), "utf8");
}

function normalizeNewlines(value: string): string {
  return value.replace(/\r\n/g, "\n");
}

function collectRustFiles(dir: string, out: string[] = []): string[] {
  for (const entry of fs.readdirSync(dir, { withFileTypes: true })) {
    const full = path.join(dir, entry.name);
    if (entry.isDirectory()) {
      collectRustFiles(full, out);
    } else if (entry.isFile() && entry.name.endsWith(".rs")) {
      out.push(full);
    }
  }
  return out;
}

function hasBalancedBraces(source: string): boolean {
  let depth = 0;
  let inLineComment = false;
  let blockCommentDepth = 0;
  let inString = false;
  let inChar = false;
  let rawHashes: number | null = null;
  let escapeNext = false;

  for (let i = 0; i < source.length; i += 1) {
    const ch = source[i];
    const next = source[i + 1];

    if (inLineComment) {
      if (ch === "\n") inLineComment = false;
      continue;
    }
    if (blockCommentDepth > 0) {
      if (ch === "/" && next === "*") {
        blockCommentDepth += 1;
        i += 1;
      } else if (ch === "*" && next === "/") {
        blockCommentDepth -= 1;
        i += 1;
      }
      continue;
    }
    if (rawHashes !== null) {
      if (ch === '"') {
        let matched = true;
        for (let k = 1; k <= rawHashes; k += 1) {
          if (source[i + k] !== "#") {
            matched = false;
            break;
          }
        }
        if (matched) {
          i += rawHashes;
          rawHashes = null;
        }
      }
      continue;
    }
    if (inString) {
      if (escapeNext) {
        escapeNext = false;
      } else if (ch === "\\") {
        escapeNext = true;
      } else if (ch === '"') {
        inString = false;
      }
      continue;
    }
    if (inChar) {
      if (escapeNext) {
        escapeNext = false;
      } else if (ch === "\\") {
        escapeNext = true;
      } else if (ch === "'") {
        inChar = false;
      }
      continue;
    }

    if (ch === "/" && next === "/") {
      inLineComment = true;
      i += 1;
      continue;
    }
    if (ch === "/" && next === "*") {
      blockCommentDepth = 1;
      i += 1;
      continue;
    }
    if (ch === "r" || (ch === "b" && next === "r")) {
      const start = ch === "b" ? i + 2 : i + 1;
      let j = start;
      while (source[j] === "#") j += 1;
      if (source[j] === '"') {
        rawHashes = j - start;
        i = j;
        continue;
      }
    }
    if (ch === '"') {
      inString = true;
      continue;
    }
    // Distinguish char literal from Rust lifetime `'a`
    if (ch === "'") {
      if (next === "\\") {
        inChar = true;
        escapeNext = false;
        continue;
      }
      if (source[i + 2] === "'" && next !== "'") {
        inChar = true;
        continue;
      }
      continue;
    }

    if (ch === "{") depth += 1;
    else if (ch === "}") {
      depth -= 1;
      if (depth < 0) return false;
    }
  }

  return depth === 0 && !inString && !inChar && rawHashes === null && blockCommentDepth === 0;
}

test("CANDY_REASONING_PROMPT matches byte-for-byte between frontend and Rust grader", () => {
  const tsSource = normalizeNewlines(
    readRepoFile("src/components/codex/pelican/pelicanBenchmarks.ts"),
  );
  const rsSource = normalizeNewlines(
    readRepoFile("src-tauri/src/modules/codex_quality_guard/candy_grader.rs"),
  );

  const tsMatch = tsSource.match(/export const CANDY_REASONING_PROMPT = `([\s\S]*?)`;/);
  const rsMatch = rsSource.match(/const CANDY_REASONING_PROMPT: &str = r#"([\s\S]*?)"#;/);

  assert.ok(tsMatch, "CANDY_REASONING_PROMPT should exist in pelicanBenchmarks.ts");
  assert.ok(rsMatch, "CANDY_REASONING_PROMPT should exist in candy_grader.rs");
  assert.equal(rsMatch[1], tsMatch[1]);
});

test("All 6 Quality Guard IPC commands and event match between TS service, Rust commands, and lib.rs", () => {
  const tsService = readRepoFile("src/services/codexQualityGuardService.ts");
  const rsCommands = readRepoFile("src-tauri/src/commands/codex_quality_guard_commands.rs");
  const rsLib = readRepoFile("src-tauri/src/lib.rs");
  const rsMod = readRepoFile("src-tauri/src/modules/codex_quality_guard/mod.rs");

  const expectedCommands: Array<{ name: string; tsArgs: string[]; rsArgs: string[] }> = [
    { name: "codex_quality_guard_get_state", tsArgs: [], rsArgs: [] },
    {
      name: "codex_quality_guard_update_config",
      tsArgs: ["config", "clearQuarantinedOnDisable"],
      rsArgs: ["config", "clear_quarantined_on_disable"],
    },
    {
      name: "codex_quality_guard_probe_account",
      tsArgs: ["accountId"],
      rsArgs: ["account_id"],
    },
    {
      name: "codex_quality_guard_probe_pool",
      tsArgs: ["quarantinedOnly"],
      rsArgs: ["quarantined_only"],
    },
    {
      name: "codex_quality_guard_restore_account",
      tsArgs: ["accountId"],
      rsArgs: ["account_id"],
    },
    {
      name: "codex_quality_guard_get_account_history",
      tsArgs: ["accountId", "limit"],
      rsArgs: ["account_id", "limit"],
    },
  ];

  for (const spec of expectedCommands) {
    assert.ok(
      tsService.includes(`"${spec.name}"`),
      `TS service must invoke ${spec.name}`,
    );
    for (const tsArg of spec.tsArgs) {
      assert.ok(
        tsService.includes(tsArg),
        `TS service ${spec.name} must pass arg ${tsArg}`,
      );
    }

    const fnMatch = rsCommands.match(
      new RegExp(`#\\[tauri::command\\]\\s*pub async fn ${spec.name}\\s*\\(([\\s\\S]*?)\\)`),
    );
    assert.ok(fnMatch, `Rust command ${spec.name} must exist with #[tauri::command]`);
    for (const rsArg of spec.rsArgs) {
      assert.ok(
        fnMatch[1].includes(rsArg),
        `Rust command ${spec.name} must declare parameter ${rsArg}`,
      );
    }

    assert.ok(
      rsLib.includes(`commands::codex_quality_guard_commands::${spec.name}`),
      `lib.rs generate_handler! must register ${spec.name}`,
    );
  }

  assert.ok(tsService.includes('"codex-quality-guard-updated"'));
  assert.ok(rsMod.includes('"codex-quality-guard-updated"'));
  assert.ok(rsLib.includes("modules::codex_quality_guard::start"));
  assert.ok(rsLib.includes("modules::codex_quality_guard::stop"));
});

test("Every CodexLocalAccessCollection initializer and gateway guard hook includes quality quarantine", () => {
  const modelsSrc = readRepoFile("src-tauri/src/models/codex_local_access.rs");
  assert.ok(modelsSrc.includes("pub quality_quarantined_account_ids: Vec<String>"));
  assert.ok(modelsSrc.includes("pub manual_paused: bool"));
  assert.ok(modelsSrc.includes("pub quality_quarantined: bool"));

  const rustFiles = collectRustFiles(path.join(repoRoot, "src-tauri", "src"));
  for (const file of rustFiles) {
    const content = readRepoFile(path.relative(repoRoot, file));
    const matches = [...content.matchAll(/CodexLocalAccessCollection\s*\{/g)];
    for (const match of matches) {
      const start = match.index ?? 0;
      const prefix = content.slice(Math.max(0, start - 32), start);
      if (/->\s*$/.test(prefix) || /\bstruct\s+$/.test(prefix)) {
        continue;
      }
      let depth = 0;
      let end = start;
      for (let i = content.indexOf("{", start); i < content.length; i += 1) {
        if (content[i] === "{") depth += 1;
        else if (content[i] === "}") {
          depth -= 1;
          if (depth === 0) {
            end = i + 1;
            break;
          }
        }
      }
      const block = content.slice(start, end);
      const hasField = block.includes("quality_quarantined_account_ids");
      const hasSpread = /\.\.[A-Za-z0-9_:().]+/.test(block);
      assert.ok(
        hasField || hasSpread,
        `${path.relative(repoRoot, file)} CodexLocalAccessCollection literal must initialize quality_quarantined_account_ids or use ..`,
      );
    }
  }

  const collectionSrc = readRepoFile("src-tauri/src/modules/codex_local_access_collection.rs");
  assert.match(collectionSrc, /current\s*\.\s*get\("qualityQuarantinedAccountIds"\)/);

  const membersSrc = readRepoFile("src-tauri/src/modules/codex_local_access_service_members.rs");
  assert.ok(membersSrc.includes("service_account_quality_quarantined"));
  assert.ok(membersSrc.includes("effective_paused_account_ids"));

  const sidecarSrc = readRepoFile("src-tauri/src/modules/codex_local_access_sidecar_config.rs");
  assert.ok(sidecarSrc.includes("effective_paused_account_ids(collection)"));

  const localAccessMod = readRepoFile("src-tauri/src/modules/codex_local_access.rs");
  for (const includeMatch of localAccessMod.matchAll(/include!\("([^"]+)"\);/g)) {
    const includedPath = path.join(repoRoot, "src-tauri", "src", "modules", includeMatch[1]);
    assert.ok(
      fs.existsSync(includedPath),
      `Included file ${includeMatch[1]} must exist`,
    );
  }

  for (const file of rustFiles) {
    const relPath = path.relative(repoRoot, file).replace(/\\/g, "/");
    assert.ok(
      hasBalancedBraces(readRepoFile(relPath)),
      `${relPath} must have balanced delimiters`,
    );
  }
});
