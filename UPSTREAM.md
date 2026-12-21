# Upstream provenance

- Bilirec fork: **the repository root** (Go module root)
  - Upstream: https://github.com/bilirec/bilirec
  - Pinned tag: `v0.4.1`
  - Pinned commit: `9e9fd62703d6a52948134cfa8c1f39d0f49aff90`
  - `v0.4.1` was synced with a real Git merge (`git merge --no-ff v0.4.1`, 8 upstream
    commits since `v0.4.0`) so the upstream commits and their original authorship remain in
    the fork history; no cherry-pick / squash / rebase. Conflict resolution is recorded in
    `docs/DECISIONS.md` D025. The previous `v0.4.0` sync used the same method (D022), as did
    `v0.3.1` → `v0.3.2` (D021).
  - License: MIT (see `LICENSES/Bilirec-MIT.txt`; upstream notice preserved in NOTICE)
  - The upstream tree is overlaid at the root (`.git` removed) so the whole workspace is one git repo;
    our additions live in `rust/`, `web/`, `deploy/`, `scripts/`, `testdata/`, `docs/`.
  - The old root `Dockerfile` and `.github/` are intentionally not restored; this fork uses
    `deploy/` and `.forgejo/` instead. `.github/workflows/test.yaml` stays deleted during the
    `v0.4.1` merge (the upstream file is not brought back); CI lives in `.forgejo/`.
    Upstream's root `.cursor/skills` are not vendored either, matching the existing exclusion
    of the web upstream's `.cursor/` rules.
  - To re-sync: fetch upstream `main` and merge the desired release tag into `dev`;
    resolve conflicts in favor of the fork's deploy/CI layout, then update this file.
  - 2026-12-14: `v0.5.0` 未整 tag merge；只回移了安全与录制正确性 P0-P1（见
    `docs/DECISIONS.md` D026），pinned tag 仍为 `v0.4.1`。
  - 2026-12-22: 重新 fetch 核对，`upstream/main` 与 `upstream/develop` 仍为 `v0.5.0`
    （`f553db5`），没有新提交；本仓库已按 D026/D027 回移的范围不变，pinned tag 仍为
    `v0.4.1`。

- Reference sources (read-only, NOT distributed, gitignored under `refs/`):
  - https://github.com/BililiveRecorder/BililiveRecorder — GPL-3.0-only; FLV repair behavior reference.
    - 2026-12-22 快照更新到 `7c223ae0ca32fe96201d18b6558ad066f8082844`（`dev`，2026-11-24）。
      自上一快照以来只有 .NET 10 升级、NuGet/npm 依赖刷新、WBI 暴露给用户脚本等改动，
      FLV 规则/管线逻辑没有变化（`RemoveDuplicatedChunkRule` 仅改 farmhash API 用法）。
  - https://github.com/biliup/biliup — MIT; streamlink/ffmpeg downloader reference.
    - 2026-12-22 快照从 `v1.3.1`（`336de37`）更新到 `v1.5.1`（`13b5fb2`），共 129 个提交。
      只追踪与录制/下载相关的改动；本轮实际回移的子集与未移植候选见 `docs/DECISIONS.md`
      D032。客户端/上传/移动端/编辑器/多平台 VOD 等改动不适用于本 fork。

- Frontend (vendored, source only): `web/`
  - Upstream: https://github.com/bilirec/bilirec-web
  - Pinned commit: `6ad96b04b5c7af033d3c60698fa3bc8176f47728`
    (previously `ab62df3f56ee05f03236bf83527b62bd487219ab`)
  - License: MIT (see `web/LICENSE`)
  - Sync method: `web/` carries no Git history in this fork, so the move from `ab62df3` to
    `6ad96b0` (25 upstream commits) was ported via a temporary Git repository doing a
    three-way merge: pinned `ab62df3` tree → fork's vendored tree (local customizations) →
    `git merge` of the upstream `6ad96b0` tree, then copied back into `web/`
    (excluding upstream `.cursor/` rules). The temporary repository is not part of this repo.
  - Local customizations kept after the merge: downloader picker on the record-start form;
    downloader / repair / source-format badges on recording cards; batch FLV repair list and
    repair page; local Settings / Logs / Repair / Converts / Restart pages; three-language UI
    including a full `en` resource; list sort controls; and the recording date-range filter
    merged into the files view.
  - Upstream additions now included: preview/playback rewrite (FLV/TS/fMP4, DVR review,
    adjustable buffer), Document Picture-in-Picture, VOD VTT subtitle track with a draggable
    resizable overlay, file-page date range filter, optional danmaku-sidecar deletion when
    deleting a video, card badge layout, emote/danmaku track fixes. New dependencies:
    `flv.js`, `mpegts.js`; `react-day-picker` upgraded to v10.
  - Built with pnpm; `node_modules/` and `dist/` are gitignored.

- License of this repository: GPL-3.0-only (because `rust/crates/flv-repair` is a port of
  BililiveRecorder.Flv processing logic). MIT notices for Bilirec and bilirec-web are preserved
  in NOTICE.
