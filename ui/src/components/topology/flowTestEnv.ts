// jsdom has no ResizeObserver, which React Flow creates for its pane. The
// map gives every card its size and handles up front, so nothing needs
// measuring: an observer that never reports is enough for tests.
class SilentResizeObserver {
  observe() {}
  unobserve() {}
  disconnect() {}
}

if (typeof globalThis.ResizeObserver === "undefined") {
  globalThis.ResizeObserver = SilentResizeObserver as unknown as typeof ResizeObserver;
}
