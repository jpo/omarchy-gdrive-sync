import test from "node:test"
import assert from "node:assert/strict"
import { createRequire } from "node:module"

const require = createRequire(import.meta.url)
const Model = require("./Model.js")

test("sanitizeText neutralizes markup-shaped input and control chars", () => {
  const payload = '<img src="https://example.invalid/tracker">\n<b>evil</b>'
  const out = Model.sanitizeText(payload)
  assert.equal(out.includes("<"), false)
  assert.equal(out.includes(">"), false)
  assert.equal(out.includes("\n"), false)
  assert.equal(out, "&lt;img src=\"https://example.invalid/tracker\"&gt; &lt;b&gt;evil&lt;/b&gt;")
})

test("parseStatus parses structured JSON and prefers recent_events", () => {
  const raw = JSON.stringify({
    configured: true,
    account_email: "alice@gmail.com",
    local_dir: "/home/alice/GoogleDrive",
    session_present: true,
    session_email: "alice@gmail.com",
    service_state: "active",
    changes_cursor_active: true,
    tracked_files: 120,
    tracked_folders: 14,
    live: {
      updated_at: 1700000200,
      state: "idle",
      tracked_files: 120,
      tracked_folders: 14
    },
    last_run: {
      started_at: 1700000190,
      finished_at: 1700000200,
      status: "ok",
      uploaded: 2,
      downloaded: 1
    },
    recent_events: [
      { id: 10, occurred_at: 1700000200, action: "uploaded", rel_path: "Docs/plan.md" },
      { id: 9, occurred_at: 1700000195, action: "deleted_local", rel_path: "Docs/old.txt" }
    ],
    recent_files: [
      { rel_path: "Docs/plan.md", name: "plan.md", folder: "Docs", local_path: "/home/alice/GoogleDrive/Docs/plan.md", size: 2048, last_synced_at: 1700000200 }
    ]
  })

  const parsed = Model.parseStatus(raw)
  assert.equal(parsed.ok, true)
  assert.equal(parsed.configured, true)
  assert.equal(parsed.accountEmail, "alice@gmail.com")
  assert.equal(parsed.files.length, 2)
  assert.equal(parsed.files[0].name, "plan.md")
  assert.equal(parsed.files[0].action, "uploaded")
  assert.equal(parsed.files[0].localPath, "/home/alice/GoogleDrive/Docs/plan.md")
  // Deleted files should not carry an openable local path.
  assert.equal(parsed.files[1].localPath, "")
})

test("parseStatus falls back to recent_files when recent_events is empty", () => {
  const raw = JSON.stringify({
    configured: true,
    local_dir: "/home/alice/GoogleDrive",
    session_present: true,
    service_state: "active",
    recent_events: [],
    recent_files: [
      { rel_path: "Photos/cat.jpg", name: "cat.jpg", folder: "Photos", local_path: "/home/alice/GoogleDrive/Photos/cat.jpg", size: 512000, last_synced_at: 1700000100 }
    ]
  })
  const parsed = Model.parseStatus(raw)
  assert.equal(parsed.files.length, 1)
  assert.equal(parsed.files[0].action, "synced")
  assert.equal(Model.fileGlyph(parsed.files[0].name), "󰋩")
})

test("parseStatus rejects path traversal when building localPath", () => {
  const raw = JSON.stringify({
    configured: true,
    local_dir: "/home/alice/GoogleDrive",
    recent_events: [
      { id: 1, occurred_at: 1700000200, action: "downloaded", rel_path: "../.ssh/authorized_keys" },
      { id: 2, occurred_at: 1700000199, action: "downloaded", rel_path: "Docs/draft..v2.md" }
    ]
  })
  const parsed = Model.parseStatus(raw)
  assert.equal(parsed.files[0].localPath, "")
  assert.equal(parsed.files[1].localPath, "/home/alice/GoogleDrive/Docs/draft..v2.md")
})

test("parseStatus ignores untrusted local_path on recent_files and derives from local_dir", () => {
  const raw = JSON.stringify({
    configured: true,
    local_dir: "/home/alice/GoogleDrive",
    recent_events: [],
    recent_files: [
      { rel_path: "Docs/ok.md", name: "ok.md", local_path: "/etc/passwd", last_synced_at: 1700000100 },
      { rel_path: "../../etc/passwd", name: "passwd", local_path: "/etc/passwd", last_synced_at: 1700000090 }
    ]
  })
  const parsed = Model.parseStatus(raw)
  assert.equal(parsed.files[0].localPath, "/home/alice/GoogleDrive/Docs/ok.md")
  assert.equal(parsed.files[1].localPath, "")
})

test("shellQuote safely quotes paths containing spaces, quotes, and shell metacharacters", () => {
  assert.equal(Model.shellQuote("gdrive-sync"), "'gdrive-sync'")
  assert.equal(Model.shellQuote("/home/my user/.local/bin/gdrive-sync"), "'/home/my user/.local/bin/gdrive-sync'")
  assert.equal(Model.shellQuote("/home/o'malley/$(id)/gdrive-sync"), "'/home/o'\\''malley/$(id)/gdrive-sync'")
})

test("parseLogs cleans slog prefix and reverses to newest first", () => {
  const raw = JSON.stringify([
    { timestamp: 1700000100, level: "info", message: 'time=2026-12-06T12:00:00Z level=INFO msg="sync finished" uploaded=2 downloaded=0' },
    { timestamp: 1700000200, level: "error", message: '<img src="x"> auth failed' }
  ])
  const logs = Model.parseLogs(raw)
  assert.equal(logs.length, 2)
  assert.equal(logs[0].level, "error")
  assert.equal(logs[1].message, "sync finished · uploaded=2 downloaded=0")
})

test("deriveOverallState and barGlyph handle all UI states", () => {
  assert.equal(Model.deriveOverallState({ installed: false }), "not_installed")
  assert.equal(Model.deriveOverallState({ installed: true, configured: false }), "not_configured")
  assert.equal(Model.deriveOverallState({ installed: true, configured: true, liveState: "syncing" }), "syncing")
  assert.equal(Model.deriveOverallState({ installed: true, configured: true, sessionPresent: false, active: true }), "auth_required")
  assert.equal(Model.deriveOverallState({ installed: true, configured: true, sessionPresent: true, active: false, serviceState: "not-installed" }), "not_enabled")
  assert.equal(Model.deriveOverallState({ installed: true, configured: true, sessionPresent: true, active: false, serviceState: "inactive" }), "paused")
  assert.equal(Model.deriveOverallState({ installed: true, configured: true, sessionPresent: true, active: false }), "paused")
  assert.equal(Model.deriveOverallState({ installed: true, configured: true, sessionPresent: true, active: true, liveState: "error" }), "error")
  assert.equal(Model.deriveOverallState({ installed: true, configured: true, sessionPresent: true, active: true, liveState: "idle" }), "idle")

  assert.equal(Model.barGlyph("idle"), "󰊶")
  assert.equal(Model.barGlyph("not_enabled"), "󰊶")
  assert.equal(Model.barGlyph("syncing"), "󰘿")
  assert.equal(Model.barGlyph("auth_required"), "󰧠")
  assert.equal(Model.barGlyph("error"), "󰧠")
})

test("runSummary and relativeTime format concisely", () => {
  const nowMs = 1700000320 * 1000
  const run = { finishedAt: 1700000200, uploaded: 3, downloaded: 1, conflicts: 0, errors: 0 }
  assert.equal(Model.runSummary(run, nowMs), "2m ago · ↑3 ↓1")
})

test("parsePluginVersion, parseCliVersionOutput, and isCliOutdated handle version checks safely", () => {
  assert.equal(Model.parsePluginVersion('{"version":"0.3.0"}'), "0.3.0")
  assert.equal(Model.parsePluginVersion("not json"), "")
  assert.equal(Model.parseCliVersionOutput("gdrive-sync 0.3.0\n"), "0.3.0")
  assert.equal(Model.parseCliVersionOutput("gdrive-sync 0.3.1-dev"), "0.3.1-dev")
  assert.equal(Model.parseCliVersionOutput(""), "")
  // Unknown/empty CLI version never triggers a false-positive update loop
  assert.equal(Model.isCliOutdated("", "0.3.0"), false)
  assert.equal(Model.isCliOutdated("0.2.0", "0.3.0"), true)
  assert.equal(Model.isCliOutdated("0.3.0", "0.3.1"), true)
  // Same, newer, or local dev builds of same version should not prompt
  assert.equal(Model.isCliOutdated("0.3.0", "0.3.0"), false)
  assert.equal(Model.isCliOutdated("0.3.0-dev", "0.3.0"), false)
  assert.equal(Model.isCliOutdated("0.3.0-1-gabcdef-dirty", "0.3.0"), false)
  assert.equal(Model.isCliOutdated("0.4.0", "0.3.0"), false)
  assert.equal(Model.isCliOutdated("0.2.0", ""), false)
})

test("parseProbeOutput separates resolved binary path from JSON payload", () => {
  const probed = Model.parseProbeOutput('/home/josh/.local/bin/gdrive-sync\n{"configured":true}\n')
  assert.equal(probed.binary, "/home/josh/.local/bin/gdrive-sync")
  assert.equal(probed.payload, '{"configured":true}\n')

  const plainJson = Model.parseProbeOutput('{\n  "configured": true\n}\n')
  assert.equal(plainJson.binary, "")
  assert.equal(plainJson.payload, '{\n  "configured": true\n}\n')

  const onlyBinary = Model.parseProbeOutput("/home/josh/.local/bin/gdrive-sync\n")
  assert.equal(onlyBinary.binary, "/home/josh/.local/bin/gdrive-sync")
  assert.equal(onlyBinary.payload, "")

  const spacedPath = Model.parseProbeOutput('/home/my  user/.local/bin/gdrive-sync\n{"configured":false}\n')
  assert.equal(spacedPath.binary, "/home/my  user/.local/bin/gdrive-sync")
  assert.equal(spacedPath.payload, '{"configured":false}\n')
})
