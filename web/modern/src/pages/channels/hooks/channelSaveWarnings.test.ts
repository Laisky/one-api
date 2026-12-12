import { api } from '@/lib/api';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import type { BuildChannelSubmitPayloadOptions } from '../helpers';
import type { ChannelForm } from '../schemas';
import {
  CHANNEL_PRICING_READINESS_ENDPOINT,
  CHANNEL_PRICING_READINESS_TIMEOUT_MS,
  collectChannelSaveWarnings,
  fetchChannelPricingGaps,
  getChannelMappingWarnings,
  type ChannelPricingGap,
} from './channelSaveWarnings';

vi.mock('@/lib/api', () => ({
  api: {
    post: vi.fn(),
  },
}));

const mockApiPost = vi.mocked(api.post);

/** buildForm returns a minimal valid channel form, overridden by the given fields. */
const buildForm = (overrides: Partial<ChannelForm> = {}): ChannelForm =>
  ({
    name: 'Azure channel',
    type: 3,
    key: 'sk-secret-key-never-sent',
    base_url: 'https://example.openai.azure.com',
    other: '',
    models: ['gpt-4o', 'cyber'],
    hidden_models: [],
    model_mapping: '{"cyber": "gpt-6-cyber"}',
    model_configs: '',
    tooling: '',
    system_prompt: '',
    groups: ['default'],
    priority: 0,
    weight: 0,
    ratelimit: 0,
    config: { auth_type: 'personal_access_token', api_format: 'chat_completion' },
    inference_profile_arn_map: '',
    ...overrides,
  }) as ChannelForm;

const payloadOptions: BuildChannelSubmitPayloadOptions = {
  isEdit: true,
  watchType: 3,
  watchConfig: { auth_type: 'personal_access_token', api_format: 'chat_completion' },
};

const cyberGap = {
  model: 'cyber',
  upstream_model: 'gpt-6-cyber',
  requirement: 'token_tariff',
  message: 'model "gpt-6-cyber" requires explicit positive input and output pricing in channel model_configs',
};

describe('getChannelMappingWarnings', () => {
  it('reports unreachable keys and unknown targets with exact trimmed IDs', () => {
    const warnings = getChannelMappingWarnings(
      buildForm({ type: 1, models: ['Public-Alias'], model_mapping: '{"public-alias":"gpt-4o"," Public-Alias ":"GPT-4o"}' }),
      { 1: ['Public-Alias', 'GPT-4o'] }
    );
    expect(warnings.unreachableKeys).toEqual(['public-alias']);
    expect(warnings.unknownTargets).toEqual([{ source: 'public-alias', target: 'gpt-4o' }]);
  });

  it('skips target checks without a catalog and ignores empty or malformed mappings', () => {
    expect(getChannelMappingWarnings(buildForm({ models: ['a'], model_mapping: '{"a":"anything"}' }), {})).toEqual({
      unreachableKeys: [],
      unknownTargets: [],
    });
    expect(getChannelMappingWarnings(buildForm({ model_mapping: '' }), {})).toEqual({ unreachableKeys: [], unknownTargets: [] });
    expect(getChannelMappingWarnings(buildForm({ model_mapping: '{not json' }), {})).toEqual({ unreachableKeys: [], unknownTargets: [] });
    expect(getChannelMappingWarnings(buildForm({ model_mapping: '["a"]' }), {})).toEqual({ unreachableKeys: [], unknownTargets: [] });
  });
});

describe('getChannelMappingWarnings for a Speech-enabled Azure channel', () => {
  const speechForm = (config: Record<string, unknown>) =>
    buildForm({
      models: ['gpt-4o', 'voice'],
      model_mapping: '{"voice":"azure-speech-openai"}',
      config: { auth_type: 'personal_access_token', api_format: 'chat_completion', ...config } as ChannelForm['config'],
    });

  it('knows the Speech targets only when the Azure channel has a Speech endpoint', () => {
    const catalog = { 3: ['gpt-4o', 'tts-1'] };
    expect(getChannelMappingWarnings(speechForm({ azure_speech_endpoint: ' https://res.cognitiveservices.azure.com ' }), catalog)).toEqual({
      unreachableKeys: [],
      unknownTargets: [],
    });
    expect(getChannelMappingWarnings(speechForm({}), catalog).unknownTargets).toEqual([{ source: 'voice', target: 'azure-speech-openai' }]);
    expect(getChannelMappingWarnings(speechForm({ azure_speech_endpoint: '   ' }), catalog).unknownTargets).toEqual([
      { source: 'voice', target: 'azure-speech-openai' },
    ]);
  });

  it('still skips target checks when the provider catalog is unavailable', () => {
    const form = buildForm({
      models: ['chat', 'voice'],
      model_mapping: '{"chat":"deployment-prod","voice":"azure-speech-openai"}',
      config: {
        auth_type: 'personal_access_token',
        api_format: 'chat_completion',
        azure_speech_endpoint: 'https://res.cognitiveservices.azure.com',
      } as ChannelForm['config'],
    });
    expect(getChannelMappingWarnings(form, {})).toEqual({ unreachableKeys: [], unknownTargets: [] });
  });

  it('warns about a padded Speech target, which does not route to Speech', () => {
    const form = buildForm({
      models: ['gpt-4o', 'voice'],
      model_mapping: '{"voice":" azure-speech-openai "}',
      config: {
        auth_type: 'personal_access_token',
        api_format: 'chat_completion',
        azure_speech_endpoint: 'https://res.cognitiveservices.azure.com',
      } as ChannelForm['config'],
    });
    expect(getChannelMappingWarnings(form, { 3: ['gpt-4o', 'tts-1'] }).unknownTargets).toEqual([{ source: 'voice', target: 'azure-speech-openai' }]);
  });

  it('ignores a Speech endpoint on another channel type', () => {
    const form = { ...speechForm({ azure_speech_endpoint: 'https://res.cognitiveservices.azure.com' }), type: 1 };
    expect(getChannelMappingWarnings(form, { 1: ['gpt-4o'] }).unknownTargets).toEqual([{ source: 'voice', target: 'azure-speech-openai' }]);
  });
});

describe('fetchChannelPricingGaps', () => {
  let warn: ReturnType<typeof vi.spyOn>;

  beforeEach(() => {
    vi.clearAllMocks();
    warn = vi.spyOn(console, 'warn').mockImplementation(() => {});
  });

  afterEach(() => {
    warn.mockRestore();
  });

  it('posts the draft encoded like the save payload, without credentials, and returns the gaps', async () => {
    mockApiPost.mockResolvedValue({ data: { success: true, message: '', data: { gaps: [cyberGap] } } });

    const gaps = await fetchChannelPricingGaps(
      buildForm({ model_configs: '{\n  // JSONC comment\n  "gpt-4o": {"ratio": 1}\n}' }),
      payloadOptions
    );

    expect(gaps).toEqual([cyberGap]);
    expect(mockApiPost).toHaveBeenCalledTimes(1);
    const [url, body, config] = mockApiPost.mock.calls[0];
    expect(url).toBe(CHANNEL_PRICING_READINESS_ENDPOINT);
    expect(body).toEqual({
      type: 3,
      models: 'gpt-4o,cyber',
      model_mapping: '{"cyber":"gpt-6-cyber"}',
      model_configs: '{"gpt-4o":{"ratio":1}}',
    });
    expect(JSON.stringify(body)).not.toContain('sk-secret-key-never-sent');
    expect(config).toEqual({ timeout: CHANNEL_PRICING_READINESS_TIMEOUT_MS });
    expect(warn).not.toHaveBeenCalled();
  });

  it('sends null for cleared mapping and configs', async () => {
    mockApiPost.mockResolvedValue({ data: { success: true, data: { gaps: [] } } });

    await expect(fetchChannelPricingGaps(buildForm({ model_mapping: '', model_configs: '   ' }), payloadOptions)).resolves.toEqual([]);
    expect(mockApiPost.mock.calls[0][1]).toEqual({ type: 3, models: 'gpt-4o,cyber', model_mapping: null, model_configs: null });
  });

  it('sends only the trimmed Speech endpoint of a Speech-enabled Azure channel', async () => {
    mockApiPost.mockResolvedValue({ data: { success: true, data: { gaps: [] } } });
    const config = {
      auth_type: 'personal_access_token',
      api_format: 'chat_completion',
      azure_speech_endpoint: ' https://res.cognitiveservices.azure.com ',
      user_id: 'private-user-id',
    } as ChannelForm['config'];

    await fetchChannelPricingGaps(buildForm({ model_mapping: '', config }), { ...payloadOptions, watchConfig: config });
    await fetchChannelPricingGaps(buildForm({ model_mapping: '', type: 1, config }), { ...payloadOptions, watchType: 1, watchConfig: config });

    expect(mockApiPost.mock.calls[0][1]).toEqual({
      type: 3,
      models: 'gpt-4o,cyber',
      model_mapping: null,
      model_configs: null,
      config: '{"azure_speech_endpoint":"https://res.cognitiveservices.azure.com"}',
    });
    expect(mockApiPost.mock.calls[1][1]).toEqual({ type: 1, models: 'gpt-4o,cyber', model_mapping: null, model_configs: null });
    expect(JSON.stringify(mockApiPost.mock.calls)).not.toContain('private-user-id');
  });

  it('skips the request when the draft has no supported models or channel type', async () => {
    await expect(fetchChannelPricingGaps(buildForm({ models: [] }), payloadOptions)).resolves.toEqual([]);
    await expect(fetchChannelPricingGaps(buildForm({ type: undefined as unknown as number }), payloadOptions)).resolves.toEqual([]);
    expect(mockApiPost).not.toHaveBeenCalled();
  });

  it('fails open with a string-only console warning when the request fails', async () => {
    mockApiPost.mockRejectedValue(new Error('Request failed with status code 500'));

    await expect(fetchChannelPricingGaps(buildForm(), payloadOptions)).resolves.toEqual([]);
    expect(warn).toHaveBeenCalledTimes(1);
    expect(warn.mock.calls[0]).toHaveLength(1);
    expect(typeof warn.mock.calls[0][0]).toBe('string');
    expect(warn.mock.calls[0][0]).toContain('Request failed with status code 500');
  });

  it('fails open on an unsuccessful or malformed response', async () => {
    for (const data of [
      undefined,
      { success: false, message: 'Unsupported channel type' },
      { success: true, data: {} },
      { success: true, data: { gaps: 'none' } },
    ]) {
      mockApiPost.mockResolvedValueOnce({ data });
      await expect(fetchChannelPricingGaps(buildForm(), payloadOptions)).resolves.toEqual([]);
    }
    mockApiPost.mockResolvedValueOnce(undefined as never);
    await expect(fetchChannelPricingGaps(buildForm(), payloadOptions)).resolves.toEqual([]);
    expect(warn).toHaveBeenCalledTimes(5);
    for (const call of warn.mock.calls) {
      expect(call).toHaveLength(1);
      expect(typeof call[0]).toBe('string');
    }
    expect(warn.mock.calls[1][0]).toContain('Unsupported channel type');
  });

  it('drops malformed gap entries but keeps well-formed ones', async () => {
    mockApiPost.mockResolvedValue({
      data: { success: true, data: { gaps: [null, { model: '' }, { model: 'x', requirement: 1 }, cyberGap] } },
    });

    await expect(fetchChannelPricingGaps(buildForm(), payloadOptions)).resolves.toEqual([cyberGap]);
  });
});

/** gapFor builds a token_tariff gap for a supported model and its mapped upstream model. */
const gapFor = (model: string, upstream = model): ChannelPricingGap => ({
  model,
  upstream_model: upstream,
  requirement: 'token_tariff',
  message: `model "${upstream}" requires explicit positive input and output pricing in channel model_configs`,
});

/** respondByModels answers each readiness request from its comma-separated models: listed gaps, or a rejection. */
const respondByModels = (responses: Record<string, ChannelPricingGap[] | Error>) => {
  mockApiPost.mockImplementation(async (_url: string, body: unknown) => {
    const models = (body as { models: string }).models;
    const response = responses[models];
    if (response === undefined) throw new Error(`unexpected readiness request for ${models}`);
    if (response instanceof Error) throw response;
    return { data: { success: true, message: '', data: { gaps: response } } };
  });
};

/** requestedModels lists the models field of every readiness request sent so far. */
const requestedModels = (): string[] => mockApiPost.mock.calls.map((call) => (call[1] as { models: string }).models);

describe('collectChannelSaveWarnings', () => {
  let warn: ReturnType<typeof vi.spyOn>;
  let debug: ReturnType<typeof vi.spyOn>;

  beforeEach(() => {
    vi.clearAllMocks();
    warn = vi.spyOn(console, 'warn').mockImplementation(() => {});
    debug = vi.spyOn(console, 'debug').mockImplementation(() => {});
  });

  afterEach(() => {
    warn.mockRestore();
    debug.mockRestore();
  });

  // The complete provider catalog (/api/models). gpt-6-cyber needs operator pricing, so the
  // zero-config suggestions (/api/models/defaults) leave it out, but it is still a known target.
  const catalog = { 3: ['gpt-4o', 'gpt-4o-mini', 'gpt-6-cyber'] };
  const loaded = buildForm({ models: ['gpt-4o', 'cyber'], model_mapping: '{"cyber": "gpt-6-cyber", "ghost": "retired-model"}' });

  it('creating a channel shows every warning', async () => {
    respondByModels({ 'gpt-4o,cyber': [cyberGap] });

    const warnings = await collectChannelSaveWarnings(loaded, { baseline: null, modelsCatalog: catalog, payloadOptions });

    expect(warnings.pricingGaps).toEqual([cyberGap]);
    expect(warnings.unreachableKeys).toEqual(['ghost']);
    expect(warnings.unknownTargets).toEqual([{ source: 'ghost', target: 'retired-model' }]);
    expect(requestedModels()).toEqual(['gpt-4o,cyber']);
  });

  it('suppresses pre-existing gaps and mapping warnings without any request when pricing inputs are unchanged', async () => {
    const draft = buildForm({ ...loaded, name: 'Renamed channel', priority: 5 });

    const warnings = await collectChannelSaveWarnings(draft, { baseline: loaded, modelsCatalog: catalog, payloadOptions });

    expect(warnings).toEqual({ unreachableKeys: [], unknownTargets: [], pricingGaps: [] });
    expect(mockApiPost).not.toHaveBeenCalled();
    expect(warn).not.toHaveBeenCalled();
    for (const call of debug.mock.calls) {
      expect(call).toHaveLength(1);
      expect(typeof call[0]).toBe('string');
    }
  });

  it('shows only the gap of a newly added unpriced model and runs both checks in parallel', async () => {
    const draft = buildForm({ ...loaded, models: ['gpt-4o', 'cyber', 'gpt-6-new'] });
    const newGap = gapFor('gpt-6-new');
    const pending: Array<() => void> = [];
    mockApiPost.mockImplementation((_url: string, body: unknown) => {
      const models = (body as { models: string }).models;
      const gaps = models === 'gpt-4o,cyber' ? [cyberGap] : [cyberGap, newGap];
      return new Promise((resolve) => pending.push(() => resolve({ data: { success: true, data: { gaps } } })));
    });

    const result = collectChannelSaveWarnings(draft, { baseline: loaded, modelsCatalog: catalog, payloadOptions });
    // Both requests are in flight before either answers.
    await vi.waitFor(() => expect(mockApiPost).toHaveBeenCalledTimes(2));
    expect(requestedModels().sort()).toEqual(['gpt-4o,cyber', 'gpt-4o,cyber,gpt-6-new']);
    pending.forEach((resolve) => resolve());

    const warnings = await result;
    expect(warnings.pricingGaps).toEqual([newGap]);
    // The stored mapping's problems predate the edit.
    expect(warnings.unreachableKeys).toEqual([]);
    expect(warnings.unknownTargets).toEqual([]);
  });

  it('shows mapping warnings the edit introduced while hiding the loaded ones', async () => {
    const draft = buildForm({ ...loaded, model_mapping: '{"cyber": "gpt-6-cyber", "ghost": "retired-model", "alias": "typo-model"}' });
    respondByModels({ 'gpt-4o,cyber': [cyberGap] });

    const warnings = await collectChannelSaveWarnings(draft, { baseline: loaded, modelsCatalog: catalog, payloadOptions });

    expect(warnings.unreachableKeys).toEqual(['alias']);
    expect(warnings.unknownTargets).toEqual([{ source: 'alias', target: 'typo-model' }]);
    expect(warnings.pricingGaps).toEqual([]);
  });

  it('changing the channel type shows every warning', async () => {
    const draft = buildForm({ ...loaded, type: 1 });
    respondByModels({ 'gpt-4o,cyber': [cyberGap] });

    const warnings = await collectChannelSaveWarnings(draft, {
      baseline: loaded,
      modelsCatalog: { 1: ['gpt-4o', 'gpt-4o-mini', 'gpt-6-cyber'] },
      payloadOptions: { ...payloadOptions, watchType: 1 },
    });

    expect(warnings.pricingGaps).toEqual([cyberGap]);
    expect(warnings.unreachableKeys).toEqual(['ghost']);
    expect(warnings.unknownTargets).toEqual([{ source: 'ghost', target: 'retired-model' }]);
    expect(requestedModels()).toEqual(['gpt-4o,cyber']);
  });

  it('when only the baseline check fails, hides gaps of unchanged models and shows those the edit touched', async () => {
    const baseline = buildForm({ ...loaded, models: ['gpt-4o', 'cyber', 'plain'], model_configs: '{"plain": {"ratio": 0}}' });
    // The draft adds a model and edits the configs entry of "plain", but leaves "cyber" untouched.
    const draft = buildForm({
      ...baseline,
      models: ['gpt-4o', 'cyber', 'plain', 'gpt-6-new'],
      model_configs: '{"plain": {"ratio": 0, "completion_ratio": 0}}',
    });
    const plainGap = gapFor('plain');
    const newGap = gapFor('gpt-6-new');
    respondByModels({
      'gpt-4o,cyber,plain': new Error('timeout of 5000ms exceeded'),
      'gpt-4o,cyber,plain,gpt-6-new': [cyberGap, plainGap, newGap],
    });

    const warnings = await collectChannelSaveWarnings(draft, { baseline, modelsCatalog: catalog, payloadOptions });

    expect(warnings.pricingGaps).toEqual([plainGap, newGap]);
    expect(mockApiPost).toHaveBeenCalledTimes(2);
    expect(warn.mock.calls.length).toBeGreaterThan(0);
    for (const call of warn.mock.calls) {
      expect(call).toHaveLength(1);
      expect(typeof call[0]).toBe('string');
    }
  });

  it('when only the baseline check fails, treats a remapped model as changed', async () => {
    const draft = buildForm({ ...loaded, models: ['gpt-4o', 'cyber', 'extra'], model_mapping: '{"cyber": "gpt-6-cyber-v2"}' });
    const remappedGap = gapFor('cyber', 'gpt-6-cyber-v2');
    respondByModels({
      'gpt-4o,cyber': new Error('Network Error'),
      'gpt-4o,cyber,extra': [remappedGap],
    });

    const warnings = await collectChannelSaveWarnings(draft, { baseline: loaded, modelsCatalog: catalog, payloadOptions });

    expect(warnings.pricingGaps).toEqual([remappedGap]);
  });

  it('when only the baseline check fails, treats every model as changed once the Speech endpoint changes', async () => {
    const speechLoaded = buildForm({ models: ['gpt-4o', 'voice'], model_mapping: '{"voice": "azure-speech-openai"}' });
    const config = { ...speechLoaded.config, azure_speech_endpoint: 'https://res.cognitiveservices.azure.com' } as ChannelForm['config'];
    const draft = buildForm({ ...speechLoaded, config });
    const speechGap = {
      model: 'voice',
      upstream_model: 'azure-speech-openai',
      requirement: 'azure_speech_character_tariff',
      message: 'model "azure-speech-openai" requires an Azure Speech character tariff in channel model_configs',
    };
    mockApiPost.mockImplementation(async (_url: string, body: unknown) => {
      if ((body as { config?: string }).config === undefined) throw new Error('Network Error');
      return { data: { success: true, message: '', data: { gaps: [speechGap] } } };
    });

    const warnings = await collectChannelSaveWarnings(draft, {
      baseline: speechLoaded,
      modelsCatalog: catalog,
      payloadOptions: { ...payloadOptions, watchConfig: config },
    });

    expect(warnings.pricingGaps).toEqual([speechGap]);
    expect(warnings.unknownTargets).toEqual([]);
  });

  it('fails open with no pricing gaps when the draft check fails', async () => {
    const draft = buildForm({ ...loaded, models: ['gpt-4o', 'cyber', 'gpt-6-new'] });
    respondByModels({ 'gpt-4o,cyber': [], 'gpt-4o,cyber,gpt-6-new': new Error('Request failed with status code 500') });

    const warnings = await collectChannelSaveWarnings(draft, { baseline: loaded, modelsCatalog: catalog, payloadOptions });

    expect(warnings.pricingGaps).toEqual([]);
  });

  it('treats every draft gap as new when the loaded channel had no supported models', async () => {
    const baseline = buildForm({ ...loaded, models: [] });
    respondByModels({ 'gpt-4o,cyber': [cyberGap] });

    const warnings = await collectChannelSaveWarnings(loaded, { baseline, modelsCatalog: catalog, payloadOptions });

    expect(warnings.pricingGaps).toEqual([cyberGap]);
    expect(requestedModels()).toEqual(['gpt-4o,cyber']);
  });
});

describe('collectChannelSaveWarnings against the complete provider catalog', () => {
  const GROQ = 29;
  const PRICED_TARGET = 'minimaxai/minimax-m2.7';
  // /api/models: every model the provider serves, including targets that need operator pricing.
  const fullCatalog = { [GROQ]: ['llama-3.1-8b-instant', 'openai/gpt-oss-120b', PRICED_TARGET] };
  // /api/models/defaults: zero-config Fill/Reset suggestions only.
  const defaultSuggestions = { [GROQ]: ['llama-3.1-8b-instant', 'openai/gpt-oss-120b'] };
  const groqOptions: BuildChannelSubmitPayloadOptions = { ...payloadOptions, watchType: GROQ };
  const stored = buildForm({ type: GROQ, models: ['llama-3.1-8b-instant'], model_mapping: '', model_configs: '' });
  const aliasGap = gapFor('m2', PRICED_TARGET);

  /** addAlias returns the stored channel with the new alias m2 mapped to target, plus any extra fields. */
  const addAlias = (target: string, extra: Partial<ChannelForm> = {}) =>
    buildForm({ ...stored, models: ['llama-3.1-8b-instant', 'm2'], model_mapping: `{"m2": "${target}"}`, ...extra });

  let warn: ReturnType<typeof vi.spyOn>;
  let debug: ReturnType<typeof vi.spyOn>;

  beforeEach(() => {
    vi.clearAllMocks();
    warn = vi.spyOn(console, 'warn').mockImplementation(() => {});
    debug = vi.spyOn(console, 'debug').mockImplementation(() => {});
  });

  afterEach(() => {
    warn.mockRestore();
    debug.mockRestore();
  });

  it('uses a target that is excluded from the default suggestions', () => {
    expect(fullCatalog[GROQ]).toContain(PRICED_TARGET);
    expect(defaultSuggestions[GROQ]).not.toContain(PRICED_TARGET);
  });

  it('reports nothing for a new alias pointing to an explicitly priced model excluded from the defaults', async () => {
    respondByModels({ 'llama-3.1-8b-instant': [], 'llama-3.1-8b-instant,m2': [] });

    const draft = addAlias(PRICED_TARGET, { model_configs: `{"${PRICED_TARGET}": {"ratio": 0.15, "completion_ratio": 4}}` });
    const warnings = await collectChannelSaveWarnings(draft, { baseline: stored, modelsCatalog: fullCatalog, payloadOptions: groqOptions });

    expect(warnings).toEqual({ unreachableKeys: [], unknownTargets: [], pricingGaps: [] });
    expect(mockApiPost).toHaveBeenCalledTimes(2);
  });

  it('reports only the pricing gap when the same alias lacks the required pricing', async () => {
    respondByModels({ 'llama-3.1-8b-instant': [], 'llama-3.1-8b-instant,m2': [aliasGap] });

    const warnings = await collectChannelSaveWarnings(addAlias(PRICED_TARGET), {
      baseline: stored,
      modelsCatalog: fullCatalog,
      payloadOptions: groqOptions,
    });

    expect(warnings).toEqual({ unreachableKeys: [], unknownTargets: [], pricingGaps: [aliasGap] });
  });

  it('reports a genuinely unknown target, on create and on edit', async () => {
    respondByModels({ 'llama-3.1-8b-instant': [], 'llama-3.1-8b-instant,m2': [] });
    const draft = addAlias('minimaxai/minimax-m2.7-typo');
    const unknown = [{ source: 'm2', target: 'minimaxai/minimax-m2.7-typo' }];

    const onEdit = await collectChannelSaveWarnings(draft, { baseline: stored, modelsCatalog: fullCatalog, payloadOptions: groqOptions });
    expect(onEdit.unknownTargets).toEqual(unknown);

    const onCreate = await collectChannelSaveWarnings(draft, { baseline: null, modelsCatalog: fullCatalog, payloadOptions: groqOptions });
    expect(onCreate.unknownTargets).toEqual(unknown);
  });

  it('keeps hiding an unknown target the stored channel already had', async () => {
    const baseline = addAlias('minimaxai/minimax-m2.7-typo');
    const draft = buildForm({ ...baseline, name: 'Renamed' });

    const warnings = await collectChannelSaveWarnings(draft, { baseline, modelsCatalog: fullCatalog, payloadOptions: groqOptions });

    expect(warnings).toEqual({ unreachableKeys: [], unknownTargets: [], pricingGaps: [] });
    expect(mockApiPost).not.toHaveBeenCalled();
  });
});
