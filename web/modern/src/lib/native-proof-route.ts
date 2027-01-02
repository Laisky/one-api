/** The only native continuation route that may trigger a full navigation. */
export const nativeProofContinuePath = '/auth/native/proof/continue';
const marker = 'oneapi-native-proof-pending';

/** Local marker is navigation convenience only; the server requires signed pending state. */
export function setNativeProofNavigation(pending: boolean): void {
  try {
    if (pending) sessionStorage.setItem(marker, '1');
    else sessionStorage.removeItem(marker);
  } catch { /* Native server still enforces authorization. */ }
}

/** Complete an existing native browser authorization flow without copying credentials. */
export function continueNativeProof(path?: string): boolean {
  let pending = false;
  try { pending = sessionStorage.getItem(marker) === '1'; } catch { /* Ignore storage restrictions. */ }
  if (path !== nativeProofContinuePath && !pending) return false;
  setNativeProofNavigation(false);
  window.location.assign(nativeProofContinuePath);
  return true;
}

/** Start only the fixed server-selected central front door. */
export function startCentralNativeProof(returnTo?: string | null): void {
  const suffix = returnTo ? `?${new URLSearchParams({redirect_to: returnTo}).toString()}` : '';
  window.location.assign(`/auth/native/sso-entry${suffix}`);
}
