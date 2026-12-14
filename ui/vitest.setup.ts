import { configure } from "@testing-library/dom";
import { availableParallelism, loadavg } from "node:os";
import { vi } from "vitest";

// Tests pass or fail on events, never on wall-clock time; the limits below are
// only hang guards. They grow with machine load, read when each test file
// starts, up to four times their base: a page test that steps minutes of fake
// time through act() needs many seconds of CPU on a busy machine, and a guard
// it outruns fails it although nothing hung. A timed-out body also keeps
// running and breaks every later test in its file.
const loadFactor = Math.min(4, Math.max(1, loadavg()[0] / availableParallelism()));
const hangGuard = (milliseconds: number) => Math.round(milliseconds * loadFactor);

// Each test, from its first line to its last.
vi.setConfig({ testTimeout: hangGuard(30_000) });

// findBy* and waitFor wait for one specific state on screen and return as soon
// as it appears; Testing Library's 1 s default is too tight for a render still
// on its way on a loaded machine. A call that passes its own { timeout } keeps it.
configure({ asyncUtilTimeout: hangGuard(10_000) });
