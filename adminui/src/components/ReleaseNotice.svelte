<script lang="ts">
  import type { ClientReleaseGuidance } from "../lib/types";

  export let guidance: ClientReleaseGuidance;
  export let installedVersion: string | undefined;

  const dateFormat = new Intl.DateTimeFormat("en-US", {
    timeZone: "UTC", year: "numeric", month: "short", day: "numeric",
  });
  const releasesURL = "https://github.com/openai/tunnel-client/releases";

  function releaseDate(timestamp?: string): string {
    if (!timestamp) return "";
    const date = new Date(timestamp);
    return Number.isFinite(date.getTime()) ? dateFormat.format(date) : "";
  }

  $: upgrade = guidance.upgrade;
  $: latest = guidance.latest_stable?.version || "";
  $: releaseURL = /^\d+\.\d+\.\d+$/.test(latest)
    ? `${releasesURL}/tag/v${encodeURIComponent(latest)}`
    : `${releasesURL}/latest`;
  $: releases = [
    { label: "Installed", version: guidance.current?.version || installedVersion, timestamp: guidance.current?.released_at },
    { label: "Latest stable", version: latest, timestamp: guidance.latest_stable?.released_at },
  ];
</script>

{#if upgrade === "recommended" || upgrade === "required"}
  <div
    class="release-notice span-12"
    class:required={upgrade === "required"}
    role={upgrade === "required" ? "alert" : "status"}
    aria-labelledby="client-upgrade-title"
  >
    <span class="icon" aria-hidden="true">{upgrade === "required" ? "!" : "i"}</span>
    <div>
      <h2 id="client-upgrade-title">Upgrade {upgrade}</h2>
      <div class="releases">
        {#each releases as release}
          {@const date = releaseDate(release.timestamp)}
          <div class="release">
            <span>{release.label}</span>
            <strong class="mono">{release.version || "—"}</strong>
            {#if date}<time datetime={release.timestamp}>{date}</time>{/if}
          </div>
        {/each}
      </div>
    </div>
    <a href={releaseURL} target="_blank" rel="noopener noreferrer">View release <span aria-hidden="true">↗</span></a>
  </div>
{/if}

<style>
  .release-notice {
    --accent: #d89309;
    --tint: rgba(231, 158, 0, 0.07);
    min-width: 0;
    display: grid;
    grid-template-columns: auto minmax(0, 1fr) auto;
    align-items: start;
    gap: 8px 18px;
    padding: 12px 16px;
    border: 1px solid var(--accent);
    border-inline-start-width: 4px;
    border-radius: 12px;
    background: var(--tint);
  }
  .required {
    --accent: #c5123e;
    --tint: rgba(184, 16, 51, 0.07);
  }
  @media (prefers-color-scheme: dark) {
    .release-notice { --accent: #f2b84a; --tint: rgba(242, 184, 74, 0.10); }
    .required { --accent: #ff7892; --tint: rgba(255, 120, 146, 0.10); }
  }
  .icon {
    display: grid;
    place-items: center;
    box-sizing: border-box;
    width: 21px;
    height: 21px;
    margin-top: 2px;
    border: 2px solid currentColor;
    border-radius: 50%;
    color: var(--accent);
    font-size: 14px;
    font-weight: 700;
    line-height: 1;
  }
  h2 {
    margin: 0 0 4px;
    font-size: 16px;
    font-weight: 600;
  }
  .releases, .release {
    display: flex;
    align-items: baseline;
    flex-wrap: wrap;
    gap: 4px 14px;
  }
  .releases { column-gap: 28px; }
  .release + .release {
    padding-inline-start: 28px;
    border-inline-start: 1px solid var(--border);
  }
  time { color: color-mix(in srgb, currentColor 70%, transparent); }
  a { align-self: end; }
  @media (max-width: 800px) {
    .release-notice { grid-template-columns: auto minmax(0, 1fr); gap: 8px 12px; }
    .releases { flex-direction: column; }
    .release + .release { padding: 0; border: 0; }
    a { grid-column: 2; justify-self: start; }
  }
</style>
