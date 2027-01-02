import { render, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { MemoryRouter } from "react-router";

import type { HWAccelInfo } from "@/hooks/queries/admin/system";
import PlaybackSettings from "./PlaybackSettings";
import { fakeSettingsForm } from "./settingsForm.test-support";

window.HTMLElement.prototype.hasPointerCapture ??= () => false;
window.HTMLElement.prototype.setPointerCapture ??= () => {};
window.HTMLElement.prototype.releasePointerCapture ??= () => {};
window.HTMLElement.prototype.scrollIntoView ??= () => {};

const settingsFormMock = vi.fn();
const hardwareDetectionMock = vi.fn();

vi.mock("@/hooks/useSettingsForm", () => ({
  useSettingsForm: () => settingsFormMock(),
}));
vi.mock("@/hooks/useRestartKeys", () => ({
  useRestartKeys: () => new Set<string>(),
}));
vi.mock("@/hooks/queries/admin/system", () => ({
  useHWAccelDetection: () => hardwareDetectionMock(),
}));
vi.mock("@/hooks/queries/admin/nodes", () => ({
  useAdminNodes: () => ({ data: [], isSuccess: true }),
}));
vi.mock("@/hooks/queries/admin/libraries", () => ({
  useLibraryCapabilities: () => ({ data: { trickplay: false } }),
}));
vi.mock("@/hooks/queries/admin/trickplay", () => ({
  useAdminTrickplayLibraries: () => ({ data: [], isSuccess: true }),
}));
vi.mock("@/hooks/queries/admin/markers", () => ({
  useAdminMarkerCapabilities: () => ({ data: undefined }),
}));
vi.mock("./MarkerTasksCard", () => ({ MarkerTasksCard: () => null }));

function detection(overrides: Partial<HWAccelInfo> = {}): HWAccelInfo {
  return {
    resolved: "rkmpp",
    source: "local",
    render_devices: ["/dev/dri/renderD128", "/dev/dri/renderD129"],
    render_device_details: [
      { path: "/dev/dri/renderD128", description: "GPU one" },
      { path: "/dev/dri/renderD129", description: "GPU two" },
    ],
    intel_detected: false,
    detected_backends: [{ backend: " RKMPP ", verified: true }],
    ...overrides,
  };
}

function renderPage() {
  return render(
    <MemoryRouter>
      <PlaybackSettings />
    </MemoryRouter>,
  );
}

beforeEach(() => {
  // Exercise the device picker rather than hiding it inside its disclosure.
  localStorage.setItem("silo.admin.advanced.playback.transcoding", "true");
  hardwareDetectionMock.mockReturnValue({ data: detection(), isLoading: false });
});

afterEach(() => {
  localStorage.clear();
  vi.clearAllMocks();
});

it("allows an administrator to select Rockchip MPP explicitly", async () => {
  const form = fakeSettingsForm({ "playback.hw_accel": "auto" });
  settingsFormMock.mockReturnValue(form);
  renderPage();

  await userEvent.click(screen.getByRole("combobox", { name: "Hardware acceleration" }));
  await userEvent.click(screen.getByRole("option", { name: "Rockchip MPP" }));

  expect(form.setValue).toHaveBeenCalledWith("playback.hw_accel", "rkmpp");
});

it.each(["rkmpp", "auto"])(
  "does not offer DRM render-device choices when %s uses MPP",
  (hwAccel) => {
    settingsFormMock.mockReturnValue(
      fakeSettingsForm({
        "playback.hw_accel": hwAccel,
        "playback.hw_device": "/dev/dri/renderD128",
      }),
    );
    renderPage();

    expect(screen.queryByRole("switch", { name: "GPU one" })).not.toBeInTheDocument();
    expect(screen.queryByRole("switch", { name: "GPU two" })).not.toBeInTheDocument();
    expect(screen.getByText("Detected Rockchip MPP", { exact: true })).toBeVisible();
  },
);

it("keeps a staged render-device edit recoverable after switching to MPP", async () => {
  const form = fakeSettingsForm(
    { "playback.hw_accel": "rkmpp", "playback.hw_device": "/dev/dri/renderD128" },
    { dirty: ["playback.hw_device"], persisted: { "playback.hw_device": "" } },
  );
  settingsFormMock.mockReturnValue(form);
  renderPage();

  expect(screen.getByRole("switch", { name: "GPU one" })).toBeChecked();
  expect(screen.getByRole("switch", { name: "GPU two" })).toBeDisabled();
  await userEvent.click(screen.getByRole("switch", { name: "GPU one" }));
  expect(form.resetValue).toHaveBeenCalledWith("playback.hw_device");
});

it.each(["qsv", "vaapi"])("retains DRM device selection for %s", (hwAccel) => {
  settingsFormMock.mockReturnValue(fakeSettingsForm({ "playback.hw_accel": hwAccel }));
  renderPage();

  expect(screen.getByRole("switch", { name: "GPU one" })).toBeEnabled();
  expect(screen.getByRole("switch", { name: "GPU two" })).toBeEnabled();
});

it.each([
  ["local", [], "Mali OpenCL not found on this server"],
  [
    "transcode_node",
    [{ mode: "hardware", backend: "qsv", filter: "silo_tonemap_opencl", source_kinds: ["pq"] }],
    "Mali OpenCL not found on the transcode node",
  ],
  [
    "local",
    [{ mode: "hardware", backend: "rkmpp", filter: "silo_tonemap_opencl", source_kinds: ["pq"] }],
    "Detected Mali OpenCL",
  ],
] as const)(
  "reports Mali OpenCL separately from MPP encoding (%s)",
  (source, capabilities, status) => {
    settingsFormMock.mockReturnValue(fakeSettingsForm({ "playback.hw_accel": "rkmpp" }));
    hardwareDetectionMock.mockReturnValue({
      data: detection({
        source,
        tone_map_capabilities: capabilities.map((cap) => ({
          ...cap,
          source_kinds: [...cap.source_kinds],
        })),
      }),
      isLoading: false,
    });
    renderPage();

    expect(screen.getByRole("switch", { name: "Hardware HDR tone mapping" })).toBeEnabled();
    expect(screen.getByText(status, { exact: true })).toBeVisible();
  },
);
