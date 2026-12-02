import { render, within } from "@testing-library/svelte";

import OverviewPanel from "../OverviewPanel.svelte";
import { jsonResponse, mockFetch } from "../../test/mockFetch";

describe("OverviewPanel", () => {
  const current = { version: "0.0.20", released_at: "2026-11-06T00:00:00Z" };
  const latest = { version: "0.0.23", released_at: "2026-11-30T20:30:00-05:00" };

  it.each([
    ["recommended", "status"],
    ["required", "alert"],
  ])("renders %s upgrade guidance before the client card", async (upgrade, role) => {
    mockFetch(async () => jsonResponse({
      version: current.version,
      tunnel_metadata: { client_release: { upgrade, latest_stable: latest, current } },
    }));
    const view = render(OverviewPanel, { active: true });
    const notice = await view.findByRole(role, { name: `Upgrade ${upgrade}` });
    expect(notice.nextElementSibling?.textContent).toContain("Client");
    const fields = within(notice);
    expect(fields.getByText("Installed")).toBeTruthy();
    expect(fields.getByText(current.version)).toBeTruthy();
    expect(fields.getByText("Nov 6, 2026")).toBeTruthy();
    expect(fields.getByText("Latest stable")).toBeTruthy();
    expect(fields.getByText(latest.version)).toBeTruthy();
    expect(fields.getByText("Dec 1, 2026").getAttribute("datetime")).toBe(latest.released_at);
    const link = fields.getByRole("link", { name: "View release" });
    expect(link.getAttribute("href")).toBe("https://github.com/openai/tunnel-client/releases/tag/v0.0.23");
    expect(link.getAttribute("rel")).toContain("noopener");
  });

  it.each([
    ["legacy status", undefined],
    ["no upgrade hint", { latest_stable: latest }],
    ["unknown upgrade hint", { latest_stable: latest, upgrade: "future" }],
  ])("leaves the client card first for %s", async (_name, client_release) => {
    mockFetch(async () => jsonResponse({ version: "test", tunnel_metadata: { client_release } }));
    const view = render(OverviewPanel, { active: true });
    await view.findByText("test");
    expect(view.getByText("Client").closest(".card")?.previousElementSibling).toBeNull();
    expect(view.queryByRole("link", { name: "View release" })).toBeNull();
  });

  it("uses the running version when the installed release is unknown and keeps the link on GitHub", async () => {
    mockFetch(async () => jsonResponse({
      version: "0.0.22-dev",
      tunnel_metadata: { client_release: {
        upgrade: "required",
        latest_stable: { version: "../untrusted", released_at: "invalid" },
      } },
    }));
    const view = render(OverviewPanel, { active: true });
    const notice = await view.findByRole("alert");
    expect(within(notice).getByText("0.0.22-dev")).toBeTruthy();
    expect(notice.querySelector("time")).toBeNull();
    expect(within(notice).getByRole("link").getAttribute("href"))
      .toBe("https://github.com/openai/tunnel-client/releases/latest");
  });

  it("renders control-plane proxy summary", async () => {
    mockFetch(async (url) => {
      if (url.includes("/api/status")) {
        return jsonResponse({
          version: "test",
          client_instance_id: "instance-test",
          channels: [],
          control_plane_route: {
            kind: "control_plane",
            name: "control-plane",
            route_mode: "proxy",
            proxy_id: "proxy-cp",
            proxy_url: "http://proxy.control:8080",
            proxy_source: "env:HTTPS_PROXY",
          },
          mcp_routes: [],
        });
      }
      return new Response("not found", { status: 404, statusText: "Not Found" });
    });

    const { findByText } = render(OverviewPanel, { active: true });

    expect(await findByText("Instance ID")).toBeTruthy();
    expect(await findByText("instance-test")).toBeTruthy();
    expect(await findByText("Proxy mode")).toBeTruthy();
    expect(await findByText("proxy-cp")).toBeTruthy();
    expect(await findByText("http://proxy.control:8080")).toBeTruthy();
    expect(await findByText("env:HTTPS_PROXY")).toBeTruthy();
  });
});
