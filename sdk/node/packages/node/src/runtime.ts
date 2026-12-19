import { monitorEventLoopDelay } from "node:perf_hooks";
import type { Meter } from "@opentelemetry/api";

export type Dispose = () => void;

export function startRuntimeMetrics(meter: Meter, intervalMs: number): Dispose {
  const lag = monitorEventLoopDelay({ resolution: 20 });
  lag.enable();
  let lastLagSeconds = 0;
  let disposed = false;
  const sampleLag = () => {
    lastLagSeconds = Number.isFinite(lag.mean) ? lag.mean / 1e9 : 0;
    lag.reset();
  };
  sampleLag();
  const timer = setInterval(sampleLag, intervalMs);
  timer.unref();
  const lagGauge = meter.createObservableGauge("nodejs.eventloop.delay.mean", { unit: "s" });
  const heapUsedGauge = meter.createObservableGauge("process.runtime.nodejs.memory.heap.used", { unit: "By" });
  const heapTotalGauge = meter.createObservableGauge("process.runtime.nodejs.memory.heap.total", { unit: "By" });
  const activeHandlesGauge = meter.createObservableGauge("process.runtime.nodejs.active_handles", { unit: "{handle}" });
  const batchCallback = (result: { observe: (instrument: ReturnType<Meter["createObservableGauge"]>, value: number) => void }) => {
    const memory = process.memoryUsage();
    const activeCount =
      typeof process.getActiveResourcesInfo === "function"
        ? process.getActiveResourcesInfo().length
        : ((process as unknown as { _getActiveHandles?: () => unknown[] })._getActiveHandles?.() ?? []).length;
    result.observe(lagGauge, lastLagSeconds);
    result.observe(heapUsedGauge, memory.heapUsed);
    result.observe(heapTotalGauge, memory.heapTotal);
    result.observe(activeHandlesGauge, activeCount);
  };
  meter.addBatchObservableCallback(batchCallback, [lagGauge, heapUsedGauge, heapTotalGauge, activeHandlesGauge]);
  return () => {
    if (disposed) return;
    disposed = true;
    meter.removeBatchObservableCallback(batchCallback, [lagGauge, heapUsedGauge, heapTotalGauge, activeHandlesGauge]);
    clearInterval(timer);
    lag.disable();
  };
}

export const registerRuntimeMetrics: (meter: Meter, intervalMs: number) => Dispose = startRuntimeMetrics;
