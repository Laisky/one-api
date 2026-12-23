import { api } from '@/lib/api';
import { settleUntil } from '@/test/settle';
import { act, render, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { MemoryRouter, Route, Routes } from 'react-router-dom';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { EditChannelPage } from '../EditChannelPage';

const mockNotify = vi.hoisted(() => vi.fn());

vi.mock('@/components/ui/notifications', () => ({
  useNotifications: () => ({ notify: mockNotify }),
}));

vi.mock('@/lib/api', () => ({
  api: {
    get: vi.fn(),
    post: vi.fn(),
    put: vi.fn(),
  },
}));

const mockApiGet = vi.mocked(api.get);

const GROQ = 29;
// The complete Groq provider catalog: minimaxai/minimax-m2.7 is a valid upstream model that needs
// operator pricing, so the zero-config default suggestions exclude it.
const FULL_GROQ_CATALOG = ['llama-3.1-8b-instant', 'openai/gpt-oss-120b', 'minimaxai/minimax-m2.7'];
const DEFAULT_GROQ_MODELS = ['llama-3.1-8b-instant', 'openai/gpt-oss-120b'];
const STORED_MODELS = ['llama-3.1-8b-instant', 'm2'];
const UNAVAILABLE_NOTICE = /Default model suggestions could not be loaded/;

/**
 * DefaultsMode decides how one /api/models/defaults request answers: `ok` with the suggestions,
 * `not-found` like a server that predates the endpoint (HTTP 404), and every other mode like a
 * transient failure of a server that has it.
 */
type DefaultsMode = 'ok' | 'not-found' | 'server-error' | 'network' | 'unsuccessful' | 'malformed';

/** httpError returns an axios-shaped rejection carrying the supplied HTTP status. */
const httpError = (status: number) =>
  Object.assign(new Error(`Request failed with status code ${status}`), {
    isAxiosError: true,
    response: { status, data: { error: { message: 'Invalid URL (GET /api/models/defaults)' } } },
  });

/** answerDefaults returns the response promise for one /api/models/defaults request in the supplied mode. */
const answerDefaults = (mode: DefaultsMode) => {
  switch (mode) {
    case 'ok':
      return Promise.resolve({ data: { success: true, data: { [GROQ]: DEFAULT_GROQ_MODELS } } });
    case 'not-found':
      return Promise.reject(httpError(404));
    case 'server-error':
      return Promise.reject(httpError(500));
    case 'network':
      return Promise.reject(Object.assign(new Error('Network Error'), { isAxiosError: true, code: 'ERR_NETWORK', request: {} }));
    case 'unsuccessful':
      return Promise.resolve({ data: { success: false, message: 'temporarily unavailable' } });
    case 'malformed':
      return Promise.resolve({ data: '<html>not json</html>' });
  }
};

/**
 * mockGroqChannelApi routes every GET the channel editor makes for one stored Groq channel that maps
 * the alias `m2` to minimaxai/minimax-m2.7. `defaults` lists how successive /api/models/defaults
 * requests answer; the last mode repeats.
 */
function mockGroqChannelApi(...defaults: DefaultsMode[]) {
  let defaultsRequests = 0;
  mockApiGet.mockImplementation((url: string) => {
    if (url.startsWith('/api/group/')) {
      return Promise.resolve({ data: { success: true, data: ['default'] } });
    }
    if (url.startsWith('/api/channel/default-pricing')) {
      return Promise.resolve({ data: { success: true, data: { model_configs: '{}', tooling: '{}' } } });
    }
    if (url.startsWith('/api/channel/metadata')) {
      return Promise.resolve({ data: { success: true, data: { default_base_url: 'https://api.groq.com/openai' } } });
    }
    if (url.startsWith('/api/channel/1')) {
      return Promise.resolve({
        data: {
          success: true,
          data: {
            id: 1,
            type: GROQ,
            name: 'Groq',
            models: STORED_MODELS.join(','),
            model_mapping: '{"m2":"minimaxai/minimax-m2.7"}',
            group: 'default',
            config: '{}',
            tooling: '{}',
          },
        },
      });
    }
    if (url.startsWith('/api/models/defaults')) {
      const mode = defaults[Math.min(defaultsRequests, defaults.length - 1)];
      defaultsRequests += 1;
      return answerDefaults(mode);
    }
    if (url.startsWith('/api/models')) {
      return Promise.resolve({ data: { success: true, data: { [GROQ]: FULL_GROQ_CATALOG } } });
    }
    return Promise.resolve({ data: { success: false } });
  });
}

/** defaultsRequestCount counts the /api/models/defaults requests made so far. */
const defaultsRequestCount = () => mockApiGet.mock.calls.filter((call) => call[0] === '/api/models/defaults').length;

/** flushRequests lets settled request promises and their state updates commit. */
const flushRequests = async () => {
  await act(async () => {
    await new Promise((resolve) => setTimeout(resolve, 0));
  });
};

/** renderEditChannel renders the channel editor for channel 1 inside a router. */
function renderEditChannel() {
  return render(
    <MemoryRouter initialEntries={['/channels/edit/1']}>
      <Routes>
        <Route path="/channels/edit/:id" element={<EditChannelPage />} />
      </Routes>
    </MemoryRouter>
  );
}

/** renderSettledEditor renders the editor and waits until the stored channel, the complete catalog and the first defaults request settled. */
async function renderSettledEditor() {
  renderEditChannel();
  await settleUntil(() => screen.queryByTitle('minimaxai/minimax-m2.7') !== null && defaultsRequestCount() > 0);
  expect(defaultsRequestCount()).toBe(1);
  await flushRequests();
}

/** selectedModelNames lists the supported models shown as removable chips, in display order. */
function selectedModelNames(): string[] {
  return screen
    .queryAllByRole('button', { name: /^Remove / })
    .map((button) => (button.getAttribute('aria-label') ?? '').replace(/^Remove /, ''))
    .filter((name) => !name.startsWith('group '));
}

/** catalogWarnings returns the console warnings the catalog loader emitted about the default suggestions. */
const catalogWarnings = (warn: ReturnType<typeof vi.spyOn>) =>
  warn.mock.calls.filter((call: unknown[]) => String(call[0]).includes('default model suggestions'));

describe('EditChannelPage model catalogs', () => {
  let warn: ReturnType<typeof vi.spyOn>;

  beforeEach(() => {
    vi.clearAllMocks();
    warn = vi.spyOn(console, 'warn').mockImplementation(() => {});
  });

  afterEach(() => {
    warn.mockRestore();
  });

  it('offers the complete catalog, recognizes explicitly priced targets, and fills only default suggestions', async () => {
    mockGroqChannelApi('ok');
    const user = userEvent.setup();
    renderEditChannel();
    await settleUntil(() => screen.queryByText('Fill Related Models (2)') !== null);

    const fillRelated = screen.getByRole('button', { name: 'Fill Related Models (2)' });
    const fillAll = screen.getByRole('button', { name: 'Fill All Supported Models (2)' });

    // The selector offers every provider model, including the one excluded from the defaults.
    expect(screen.getByTitle('minimaxai/minimax-m2.7')).toBeInTheDocument();
    // A valid catalog target is not reported as unknown just because it is not a default suggestion.
    expect(screen.queryByText(/mapping targets are not recognized/)).not.toBeInTheDocument();

    await user.click(screen.getByRole('button', { name: 'Clear' }));
    expect(selectedModelNames()).toEqual([]);
    await user.click(fillRelated);
    await waitFor(() => expect(selectedModelNames()).toEqual(DEFAULT_GROQ_MODELS));

    await user.click(screen.getByRole('button', { name: 'Clear' }));
    await user.click(fillAll);
    await waitFor(() => expect(selectedModelNames()).toEqual(DEFAULT_GROQ_MODELS));
  });

  it('falls back to the complete catalog for Fill only when the server lacks the defaults endpoint (HTTP 404)', async () => {
    mockGroqChannelApi('not-found');
    const user = userEvent.setup();
    renderEditChannel();
    await settleUntil(() => screen.queryByText('Fill Related Models (3)') !== null);

    const fillRelated = screen.getByRole('button', { name: 'Fill Related Models (3)' });
    expect(screen.getByRole('button', { name: 'Fill All Supported Models (3)' })).toBeInTheDocument();
    expect(screen.queryByText(UNAVAILABLE_NOTICE)).not.toBeInTheDocument();
    const warnings = catalogWarnings(warn);
    expect(warnings).toHaveLength(1);
    expect(warnings[0]).toHaveLength(1);
    expect(typeof warnings[0][0]).toBe('string');

    await user.click(screen.getByRole('button', { name: 'Clear' }));
    await user.click(fillRelated);
    await waitFor(() => expect(selectedModelNames()).toEqual(FULL_GROQ_CATALOG));
    expect(defaultsRequestCount()).toBe(1);
  });

  it.each(['server-error', 'network', 'unsuccessful', 'malformed'] as const)(
    'never fills the complete catalog when the default suggestions are unavailable (%s)',
    async (mode) => {
      mockGroqChannelApi(mode);
      const user = userEvent.setup();
      await renderSettledEditor();
      expect(selectedModelNames()).toEqual(STORED_MODELS);

      await user.click(screen.getByRole('button', { name: /^Fill Related Models/ }));
      await user.click(screen.getByRole('button', { name: /^Fill All Supported Models/ }));
      await flushRequests();

      // Fill leaves the selection untouched instead of adding operator-priced catalog models.
      expect(selectedModelNames()).toEqual(STORED_MODELS);
      expect(screen.getByText(UNAVAILABLE_NOTICE)).toBeInTheDocument();
      expect(mockNotify).toHaveBeenCalledWith(expect.objectContaining({ type: 'error' }));
      // A Fill click while the suggestions are unavailable requests them again.
      expect(defaultsRequestCount()).toBeGreaterThan(1);
      const warnings = catalogWarnings(warn);
      expect(warnings.length).toBeGreaterThan(0);
      for (const warning of warnings) {
        expect(warning).toHaveLength(1);
        expect(typeof warning[0]).toBe('string');
      }
    }
  );

  it('retries the unavailable default suggestions and enables Fill once they load', async () => {
    mockGroqChannelApi('server-error', 'ok');
    const user = userEvent.setup();
    await renderSettledEditor();

    expect(screen.getByText(UNAVAILABLE_NOTICE)).toBeInTheDocument();
    await user.click(screen.getByRole('button', { name: 'Retry' }));

    const fillRelated = await screen.findByRole('button', { name: 'Fill Related Models (2)' });
    expect(screen.queryByText(UNAVAILABLE_NOTICE)).not.toBeInTheDocument();
    expect(defaultsRequestCount()).toBe(2);

    await user.click(screen.getByRole('button', { name: 'Clear' }));
    await user.click(fillRelated);
    await waitFor(() => expect(selectedModelNames()).toEqual(DEFAULT_GROQ_MODELS));
  });
});
