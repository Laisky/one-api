import { act } from '@testing-library/react';

/** MAX_SETTLE_TURNS bounds settleUntil; pages with mocked requests settle within a few turns. */
const MAX_SETTLE_TURNS = 100;

/**
 * settleUntil yields event-loop turns, committing settled request promises and their state updates,
 * until `ready` holds. Its budget is turns, not elapsed time: one mount of a large page can block for
 * most of Testing Library's 1s `findBy`/`waitFor` default on an idle machine and exceed it under CPU
 * contention. Use it only when every pending source is an already resolved mock, never a real timer.
 * @param ready - Cheap synchronous check of the rendered document.
 * @returns A promise that resolves once `ready` holds and rejects when the page stops short of it.
 */
export async function settleUntil(ready: () => boolean): Promise<void> {
  for (let turn = 0; turn < MAX_SETTLE_TURNS; turn += 1) {
    if (ready()) {
      return;
    }
    await act(async () => {
      await new Promise((resolve) => setTimeout(resolve, 0));
    });
  }
  if (!ready()) {
    throw new Error(`The page did not settle within ${MAX_SETTLE_TURNS} event-loop turns: ${document.body.textContent ?? ''}`);
  }
}
