// @vitest-environment jsdom
import {
  act,
  cleanup,
  fireEvent,
  render,
  screen,
} from "@testing-library/react";
import { StrictMode } from "react";
import { afterEach, expect, it, vi } from "vitest";
import { deferred, workspace } from "../../tests/unit/fixtures";
import type { WorkspaceProps } from "../views/workspace";
import { ErrorBoundary } from "./ErrorBoundary";

type DiscoveryModule = typeof import("../views/DiscoveryWorkspace");

async function setup() {
  const module = deferred<DiscoveryModule>();
  const started = deferred<void>();
  vi.resetModules();
  vi.doMock("../views/DiscoveryWorkspace", () => {
    started.resolve();
    return module.promise;
  });
  const { DiscoveryRoute } = await import("./DiscoveryRoute");
  return { DiscoveryRoute, module, started: started.promise };
}

afterEach(() => {
  cleanup();
  vi.doUnmock("../views/DiscoveryWorkspace");
  vi.restoreAllMocks();
});

it("shows the loading status and mounts the workspace with the latest route props", async () => {
  const { DiscoveryRoute, module, started } = await setup();
  const { props } = workspace();
  const { props: latest } = workspace();
  const current = {
    ...latest,
    id: "selected-record",
    access: { ...latest.access, subject: "current-reader" },
  };
  const mounted = vi.fn((route: WorkspaceProps) => <h1>{route.id}</h1>);
  const view = render(<DiscoveryRoute {...props} />);
  await started;
  expect(screen.getByRole("status").textContent).toBe("Loading Catalog...");
  expect(mounted).not.toHaveBeenCalled();

  view.rerender(<DiscoveryRoute {...current} />);
  await act(async () => {
    module.resolve({ default: mounted });
    await vi.dynamicImportSettled();
  });
  expect(screen.queryByRole("status")).toBeNull();
  expect(screen.getByRole("heading").textContent).toBe(current.id);
  expect(mounted).toHaveBeenCalledOnce();
  expect(mounted.mock.calls[0]?.[0]).toEqual(current);
});

it("keeps workspace input across route updates under Strict Mode", async () => {
  const { DiscoveryRoute, module, started } = await setup();
  const { props } = workspace();
  function Workspace({ id }: WorkspaceProps) {
    return (
      <>
        <h1>{id || "Catalog"}</h1>
        <label>
          Search draft
          <input />
        </label>
      </>
    );
  }
  const view = render(
    <StrictMode>
      <DiscoveryRoute {...props} />
    </StrictMode>,
  );
  await started;
  await act(async () => {
    module.resolve({ default: Workspace });
    await vi.dynamicImportSettled();
  });
  expect(screen.getByRole("heading").textContent).toBe("Catalog");
  fireEvent.change(screen.getByRole("textbox", { name: "Search draft" }), {
    target: { value: "edited search" },
  });

  view.rerender(
    <StrictMode>
      <DiscoveryRoute {...props} id="selected-record" />
    </StrictMode>,
  );
  expect(screen.getByRole("heading").textContent).toBe("selected-record");
  const draft = screen.getByRole<HTMLInputElement>("textbox", {
    name: "Search draft",
  });
  expect(draft.value).toBe("edited search");
});

it("offers reload if loading the active workspace fails", async () => {
  const { DiscoveryRoute, module, started } = await setup();
  const { props } = workspace();
  const error = new Error("Synthetic module URL");
  const consoleError = vi.spyOn(console, "error").mockImplementation(() => {});
  const view = render(
    <ErrorBoundary>
      <DiscoveryRoute {...props} />
    </ErrorBoundary>,
  );
  await started;

  await act(async () => {
    module.reject(error);
    await vi.dynamicImportSettled();
  });
  expect(screen.getByRole("heading").textContent).toBe(
    "The client could not load this view",
  );
  expect(screen.getByRole("button", { name: "Reload Catalog" })).toBeTruthy();
  expect(view.container.textContent).not.toContain(error.message);
  expect(consoleError).toHaveBeenCalled();
});

it.each(["resolves", "rejects"] as const)(
  "keeps the replacement view when an abandoned import %s",
  async (outcome) => {
    const { DiscoveryRoute, module, started } = await setup();
    const { props } = workspace();
    const mounted = vi.fn(() => <h1>Abandoned workspace</h1>);
    const view = render(
      <ErrorBoundary>
        <DiscoveryRoute {...props} />
      </ErrorBoundary>,
    );
    await started;
    view.rerender(
      <ErrorBoundary>
        <h1>Replacement view</h1>
      </ErrorBoundary>,
    );

    await act(async () => {
      if (outcome === "resolves") module.resolve({ default: mounted });
      else module.reject(new Error("Abandoned import"));
      await vi.dynamicImportSettled();
    });
    expect(screen.getByRole("heading").textContent).toBe("Replacement view");
    expect(mounted).not.toHaveBeenCalled();
  },
);
