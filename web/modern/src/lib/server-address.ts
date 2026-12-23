/**
 * publicServerAddress returns the address under which outside services reach this gateway: the
 * configured server address when the status document has one, otherwise the page's own origin. The
 * result has no trailing slash.
 */
export const publicServerAddress = (): string => {
  let configured = '';
  try {
    const status = JSON.parse(window.localStorage.getItem('status') || '{}') as { server_address?: unknown } | null;
    configured = typeof status?.server_address === 'string' ? status.server_address.trim() : '';
  } catch {
    // A malformed status document has no usable address; the origin is used instead.
  }
  return (configured || window.location.origin).replace(/\/+$/, '');
};
