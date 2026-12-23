import { Button } from '@/components/ui/button';
import { Checkbox } from '@/components/ui/checkbox';
import { Dialog, DialogContent, DialogDescription, DialogHeader, DialogTitle } from '@/components/ui/dialog';
import { FormControl, FormField, FormItem } from '@/components/ui/form';
import { Input } from '@/components/ui/input';
import { Pencil } from 'lucide-react';
import { useEffect, useState } from 'react';
import type { ChannelFormMethods, EndpointInfo } from '../schemas';
import { LabelWithHelp } from './LabelWithHelp';

interface ChannelEndpointSettingsProps {
  form: ChannelFormMethods;
  allEndpoints: EndpointInfo[];
  defaultEndpoints: string[];
  // defaultBaseURL is the channel-type default base URL, used to preview the
  // effective default endpoint URL when the admin has not set a custom base URL.
  defaultBaseURL?: string;
  tr: (key: string, defaultValue: string, options?: Record<string, unknown>) => string;
}

// buildDefaultEndpointURL renders the effective default upstream URL for an
// endpoint by joining the (trimmed) base URL with the endpoint's canonical path.
// Returns the bare path when no base URL is known yet.
const buildDefaultEndpointURL = (baseURL: string, path: string): string => {
  const trimmedBase = (baseURL || '').trim().replace(/\/+$/, '');
  if (!trimmedBase) {
    return path;
  }
  return `${trimmedBase}${path}`;
};

// Endpoint documentation with descriptions and curl examples
const ENDPOINT_DOCS: Record<string, { description: string; curlExample: string }> = {
  chat_completions: {
    description:
      'The Chat Completions API creates model responses for chat-based conversations. Send a list of messages and receive a model-generated reply. Supports both streaming and non-streaming modes.',
    curlExample: `curl https://oneapi.laisky.com/v1/chat/completions \\
  -H "Content-Type: application/json" \\
  -H "Authorization: Bearer YOUR_API_KEY" \\
  -d '{
    "model": "gpt-4",
    "messages": [
      {"role": "system", "content": "You are a helpful assistant."},
      {"role": "user", "content": "Hello!"}
    ]
  }'`,
  },
  completions: {
    description:
      'The legacy Completions API generates text completions for a given prompt. This is the original text generation API, now largely superseded by Chat Completions.',
    curlExample: `curl https://oneapi.laisky.com/v1/completions \\
  -H "Content-Type: application/json" \\
  -H "Authorization: Bearer YOUR_API_KEY" \\
  -d '{
    "model": "gpt-3.5-turbo-instruct",
    "prompt": "Once upon a time",
    "max_tokens": 100
  }'`,
  },
  embeddings: {
    description:
      'The Embeddings API converts text into numerical vector representations. These vectors can be used for semantic search, clustering, and similarity comparisons.',
    curlExample: `curl https://oneapi.laisky.com/v1/embeddings \\
  -H "Content-Type: application/json" \\
  -H "Authorization: Bearer YOUR_API_KEY" \\
  -d '{
    "model": "text-embedding-3-small",
    "input": "The quick brown fox jumps over the lazy dog"
  }'`,
  },
  moderations: {
    description:
      'The Moderations API checks whether text violates content policies. It returns categories and scores indicating the likelihood of policy violations.',
    curlExample: `curl https://oneapi.laisky.com/v1/moderations \\
  -H "Content-Type: application/json" \\
  -H "Authorization: Bearer YOUR_API_KEY" \\
  -d '{
    "input": "I want to hurt someone"
  }'`,
  },
  images_generations: {
    description:
      'The Image Generation API creates images from text descriptions. Specify a prompt and receive one or more generated images in various formats and sizes.',
    curlExample: `curl https://oneapi.laisky.com/v1/images/generations \\
  -H "Content-Type: application/json" \\
  -H "Authorization: Bearer YOUR_API_KEY" \\
  -d '{
    "model": "dall-e-3",
    "prompt": "A serene mountain landscape at sunset",
    "n": 1,
    "size": "1024x1024"
  }'`,
  },
  images_edits: {
    description:
      'The Image Edits API modifies existing images based on text instructions. Upload an image with a mask and prompt to generate edited versions.',
    curlExample: `curl https://oneapi.laisky.com/v1/images/edits \\
  -H "Authorization: Bearer YOUR_API_KEY" \\
  -F image="@original.png" \\
  -F mask="@mask.png" \\
  -F prompt="Add a rainbow in the sky" \\
  -F n=1 \\
  -F size="1024x1024"`,
  },
  audio_speech: {
    description:
      'The Text-to-Speech API converts text into spoken audio. Choose from multiple voices and output formats to generate natural-sounding speech.',
    curlExample: `curl https://oneapi.laisky.com/v1/audio/speech \\
  -H "Authorization: Bearer YOUR_API_KEY" \\
  -H "Content-Type: application/json" \\
  -d '{
    "model": "tts-1",
    "input": "Hello, how can I help you today?",
    "voice": "alloy"
  }' --output speech.mp3`,
  },
  audio_transcription: {
    description:
      'The Audio Transcription API converts spoken audio into text. Upload an audio file to receive a transcript in the specified language.',
    curlExample: `curl https://oneapi.laisky.com/v1/audio/transcriptions \\
  -H "Authorization: Bearer YOUR_API_KEY" \\
  -F file="@audio.mp3" \\
  -F model="whisper-1"`,
  },
  audio_translation: {
    description:
      'The Audio Translation API translates spoken audio into English text. Upload an audio file in any supported language to receive an English transcript.',
    curlExample: `curl https://oneapi.laisky.com/v1/audio/translations \\
  -H "Authorization: Bearer YOUR_API_KEY" \\
  -F file="@french_audio.mp3" \\
  -F model="whisper-1"`,
  },
  rerank: {
    description:
      'The Rerank API reorders a list of documents based on their relevance to a query. Useful for improving search results and retrieval-augmented generation (RAG) systems.',
    curlExample: `curl https://oneapi.laisky.com/v1/rerank \\
  -H "Content-Type: application/json" \\
  -H "Authorization: Bearer YOUR_API_KEY" \\
  -d '{
    "model": "rerank-english-v2.0",
    "query": "What is machine learning?",
    "documents": [
      "Machine learning is a subset of AI.",
      "The weather is nice today.",
      "Deep learning uses neural networks."
    ]
  }'`,
  },
  response_api: {
    description:
      "The Response API is OpenAI's newer stateful API for multi-turn conversations. It manages conversation state server-side and supports advanced features like tools and structured output.",
    curlExample: `curl https://oneapi.laisky.com/v1/responses \\
  -H "Content-Type: application/json" \\
  -H "Authorization: Bearer YOUR_API_KEY" \\
  -d '{
    "model": "gpt-4",
    "input": "What is the capital of France?"
  }'`,
  },
  claude_messages: {
    description:
      "The Claude Messages API is Anthropic's native format for interacting with Claude models. One-API converts this format to work with any supported backend.",
    curlExample: `curl https://oneapi.laisky.com/v1/messages \\
  -H "Content-Type: application/json" \\
  -H "x-api-key: YOUR_API_KEY" \\
  -H "anthropic-version: 2023-06-01" \\
  -d '{
    "model": "claude-3-opus-20240229",
    "max_tokens": 1024,
    "messages": [
      {"role": "user", "content": "Hello, Claude!"}
    ]
  }'`,
  },
  realtime: {
    description:
      'The Realtime API enables low-latency, bidirectional communication via WebSocket, and via WebRTC or SIP calls on OpenAI and Azure channels. Ideal for voice assistants and real-time interactive applications.',
    curlExample: `# WebSocket connection (use wscat or similar tool)
wscat -c "wss://api.example.com/v1/realtime?model=gpt-4o-realtime-preview" \\
  -H "Authorization: Bearer YOUR_API_KEY"

# Send message after connecting:
{"type": "response.create", "response": {"modalities": ["text"]}}`,
  },
  realtime_translation: {
    description:
      'The Realtime Translation API turns live speech into translated speech and text over WebSocket. It is billed by audio duration. WebRTC calls and client secrets are rejected because their audio cannot be metered.',
    curlExample: `# WebSocket connection (use wscat or similar tool)
wscat -c "wss://oneapi.laisky.com/v1/realtime/translations?model=gpt-realtime-translate" \\
  -H "Authorization: Bearer YOUR_API_KEY"

# Choose the target language, then stream 24 kHz mono PCM16 audio:
{"type": "session.update", "session": {"audio": {"output": {"language": "es"}}}}
{"type": "session.input_audio_buffer.append", "audio": "<base64>"}
{"type": "session.close"}`,
  },
  live: {
    description:
      "The GPT-Live API runs low-latency voice sessions at /v1/live/sessions: a WebSocket (GET; the model is chosen in the first session.start message) or WebRTC session creation (POST with an SDP offer). WebRTC sessions are metered and controlled through a server-side sideband; SIP and session-control endpoints are rejected.",
    curlExample: `# WebSocket connection (use wscat or similar tool); no query parameters are needed
wscat -c "wss://oneapi.laisky.com/v1/live/sessions" \\
  -H "Authorization: Bearer YOUR_API_KEY"

# The first message selects the model:
{"type": "session.start", "session": {"model": "gpt-live-1.2"}}

# WebRTC: create the session from your server with the browser's SDP offer
curl -X POST "https://oneapi.laisky.com/v1/live/sessions" \\
  -H "Authorization: Bearer YOUR_API_KEY" -H "Content-Type: application/json" \\
  -d '{"session":{"model":"gpt-live-1.2"},"transport":{"type":"webrtc","sdp":"<offer>"}}'`,
  },
  decisions: {
    description:
      'The Decisions API answers up to 400 questions about one shared input with scored choices. It is passed through to OpenAI unchanged, is not streamed, and bills input tokens only.',
    curlExample: `curl https://oneapi.laisky.com/v1/decisions \\
  -H "Content-Type: application/json" \\
  -H "Authorization: Bearer YOUR_API_KEY" \\
  -d '{
    "model": "gpt-6-luna",
    "input": "My package arrived damaged and I want my money back.",
    "questions": [
      {"type": "predicate", "name": "wants_refund", "instructions": "Does the customer ask for a refund?"}
    ]
  }'`,
  },
  videos: {
    description:
      'The Video Generation API creates videos from text descriptions or images. Specify prompts and parameters to generate video content.',
    curlExample: `curl https://oneapi.laisky.com/v1/videos \\
  -H "Content-Type: application/json" \\
  -H "Authorization: Bearer YOUR_API_KEY" \\
  -d '{
    "model": "video-generation-model",
    "prompt": "A cat playing piano",
    "duration": 5
  }'`,
  },
  ocr: {
    description:
      'The OCR / Layout Parsing API extracts text and layout information from documents and images. Upload a file URL and receive structured markdown results. Powered by Zhipu GLM-OCR.',
    curlExample: `curl https://oneapi.laisky.com/api/paas/v4/layout_parsing \\
  -H "Content-Type: application/json" \\
  -H "Authorization: Bearer YOUR_API_KEY" \\
  -d '{
    "model": "glm-ocr",
    "file": "https://example.com/document.pdf"
  }'`,
  },
};

export const ChannelEndpointSettings = ({ form, allEndpoints, defaultEndpoints, defaultBaseURL, tr }: ChannelEndpointSettingsProps) => {
  const [selectedEndpoint, setSelectedEndpoint] = useState<EndpointInfo | null>(null);
  // urlDraft is the editable text shown in the override input. It is seeded with
  // the stored override or the computed default when a modal opens, so admins can
  // edit directly from the default value instead of an empty field.
  const [urlDraft, setUrlDraft] = useState<string>('');
  const currentEndpoints = form.watch('config.supported_endpoints') || [];
  const endpointUrls = form.watch('config.endpoint_urls') || {};
  const baseURL = form.watch('base_url') || '';
  const endpointError = (form.formState.errors as any)?.config?.supported_endpoints?.message;

  // The effective default upstream URL for the endpoint whose modal is open.
  const selectedDefaultURL = selectedEndpoint ? buildDefaultEndpointURL(baseURL || defaultBaseURL || '', selectedEndpoint.path) : '';

  // Seed the draft when a modal opens: show the stored override if present,
  // otherwise pre-fill the computed default so it can be edited in place.
  useEffect(() => {
    if (!selectedEndpoint) {
      return;
    }
    const stored = form.getValues('config.endpoint_urls')?.[selectedEndpoint.name];
    const def = buildDefaultEndpointURL(form.getValues('base_url') || defaultBaseURL || '', selectedEndpoint.path);
    setUrlDraft(stored ?? def);
    // Re-seed only when the selected endpoint changes.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [selectedEndpoint]);

  // persistEndpointURL stores a per-endpoint override, but drops it when the value
  // is blank or equal to the computed default so the endpoint keeps following the
  // automatic (BaseURL-derived) default.
  const persistEndpointURL = (endpointName: string, value: string, defaultURL: string) => {
    const next = { ...(form.getValues('config.endpoint_urls') || {}) };
    const trimmed = value.trim();
    if (trimmed === '' || trimmed === defaultURL.trim()) {
      delete next[endpointName];
    } else {
      next[endpointName] = value;
    }
    form.setValue('config.endpoint_urls', next, { shouldDirty: true });
  };

  const handleEndpointURLInput = (value: string) => {
    if (!selectedEndpoint) {
      return;
    }
    setUrlDraft(value);
    persistEndpointURL(selectedEndpoint.name, value, selectedDefaultURL);
  };

  // resetEndpointURL restores the default value into the field and removes any
  // stored override.
  const resetEndpointURL = () => {
    if (!selectedEndpoint) {
      return;
    }
    setUrlDraft(selectedDefaultURL);
    const next = { ...(form.getValues('config.endpoint_urls') || {}) };
    delete next[selectedEndpoint.name];
    form.setValue('config.endpoint_urls', next, { shouldDirty: true });
  };

  // Determine if we're using custom endpoints or defaults
  const isUsingDefaults = currentEndpoints.length === 0;

  // Get the effective endpoints (either custom or defaults)
  const effectiveEndpoints = isUsingDefaults ? defaultEndpoints : currentEndpoints;

  const handleEndpointToggle = (endpointName: string, checked: boolean) => {
    // If currently using defaults and user makes a change, switch to custom mode
    let newEndpoints: string[];
    if (isUsingDefaults) {
      // Initialize with current defaults, then apply the change
      newEndpoints = checked ? [...defaultEndpoints, endpointName] : defaultEndpoints.filter((e) => e !== endpointName);
    } else {
      // Already in custom mode
      newEndpoints = checked ? [...currentEndpoints, endpointName] : currentEndpoints.filter((e) => e !== endpointName);
    }
    form.setValue('config.supported_endpoints', newEndpoints, {
      shouldDirty: true,
    });
  };

  const resetToDefaults = () => {
    form.setValue('config.supported_endpoints', [], {
      shouldDirty: true,
    });
  };

  const selectAll = () => {
    form.setValue(
      'config.supported_endpoints',
      allEndpoints.map((e) => e.name),
      { shouldDirty: true }
    );
  };

  const selectNone = () => {
    form.setValue('config.supported_endpoints', ['chat_completions'], {
      shouldDirty: true,
    });
  };

  if (allEndpoints.length === 0) {
    return null;
  }

  const getEndpointDoc = (name: string) => {
    return (
      ENDPOINT_DOCS[name] || {
        description: tr('endpoints.modal.no_description', 'No detailed documentation available for this endpoint.'),
        curlExample: tr('endpoints.modal.no_example', '# No example available'),
      }
    );
  };

  return (
    <div className="space-y-4">
      {/* Documentation Modal */}
      <Dialog open={!!selectedEndpoint} onOpenChange={(open) => !open && setSelectedEndpoint(null)}>
        <DialogContent className="max-w-2xl max-h-[80vh] overflow-y-auto">
          {selectedEndpoint && (
            <>
              <DialogHeader>
                <DialogTitle className="flex items-center gap-2">
                  {tr(`endpoints.${selectedEndpoint.name}.label`, selectedEndpoint.description)}
                </DialogTitle>
                <DialogDescription className="font-mono text-xs">{selectedEndpoint.path}</DialogDescription>
              </DialogHeader>
              <div className="space-y-4 mt-4">
                <div>
                  <h4 className="font-medium mb-2">{tr('endpoints.modal.description', 'Description')}</h4>
                  <p className="text-sm text-muted-foreground">
                    {tr(`endpoints.${selectedEndpoint.name}.description`, getEndpointDoc(selectedEndpoint.name).description)}
                  </p>
                </div>
                <div>
                  <h4 className="font-medium mb-2">{tr('endpoints.modal.example', 'cURL Example')}</h4>
                  <pre className="bg-muted p-4 rounded-md overflow-x-auto text-xs">
                    <code>{getEndpointDoc(selectedEndpoint.name).curlExample}</code>
                  </pre>
                </div>
                <div>
                  <div className="flex items-center justify-between gap-2 mb-2">
                    <h4 className="font-medium">{tr('endpoints.modal.url_override', 'Upstream URL Override')}</h4>
                    {urlDraft.trim() !== selectedDefaultURL.trim() && (
                      <Button type="button" variant="outline" size="sm" onClick={resetEndpointURL}>
                        {tr('endpoints.modal.url_override_reset', 'Reset to default')}
                      </Button>
                    )}
                  </div>
                  <Input
                    type="url"
                    inputMode="url"
                    autoComplete="off"
                    spellCheck={false}
                    value={urlDraft}
                    placeholder={selectedDefaultURL}
                    onChange={(e) => handleEndpointURLInput(e.target.value)}
                  />
                  <p className="text-xs text-muted-foreground mt-2">
                    {tr(
                      'endpoints.modal.url_override_help',
                      'The default endpoint URL is pre-filled. Edit it to route this endpoint to a non-standard upstream address; leave it as the default to keep following the channel base URL automatically.'
                    )}
                  </p>
                </div>
              </div>
            </>
          )}
        </DialogContent>
      </Dialog>

      <div className="flex flex-col sm:flex-row sm:items-center justify-between gap-2">
        <LabelWithHelp
          label={tr('endpoints.label', 'Supported Endpoints')}
          help={tr(
            'endpoints.help',
            "Select which API endpoints this channel supports. Click on an endpoint's info icon for details and usage examples."
          )}
        />
        <div className="flex flex-wrap items-center gap-2">
          {!isUsingDefaults && (
            <Button type="button" variant="outline" size="sm" onClick={resetToDefaults}>
              {tr('endpoints.reset_defaults', 'Reset to Defaults')}
            </Button>
          )}
          <Button type="button" variant="outline" size="sm" onClick={selectAll}>
            {tr('endpoints.select_all', 'Select All')}
          </Button>
          <Button type="button" variant="outline" size="sm" onClick={selectNone}>
            {tr('endpoints.select_none', 'Minimal')}
          </Button>
        </div>
      </div>

      <div className="grid grid-cols-1 sm:grid-cols-2 lg:grid-cols-3 gap-4">
        {allEndpoints.map((endpoint) => {
          const isChecked = effectiveEndpoints.includes(endpoint.name);
          const isDefault = defaultEndpoints.includes(endpoint.name);
          const hasCustomURL = (endpointUrls[endpoint.name] || '').trim() !== '';

          return (
            <FormField
              key={endpoint.name}
              control={form.control}
              name="config.supported_endpoints"
              render={() => (
                <FormItem className="flex flex-row items-start space-x-3 space-y-0 rounded-md border p-4">
                  <FormControl>
                    <Checkbox checked={isChecked} onCheckedChange={(checked) => handleEndpointToggle(endpoint.name, checked === true)} />
                  </FormControl>
                  <div className="space-y-1 leading-none flex-1">
                    <div className="flex items-center justify-between gap-2">
                      <span className="font-medium text-sm">{tr(`endpoints.${endpoint.name}.label`, endpoint.description)}</span>
                      <div className="flex items-center gap-1">
                        {hasCustomURL && (
                          <span className="text-xs text-primary bg-primary/10 px-1.5 py-0.5 rounded">
                            {tr('endpoints.custom_url_badge', 'custom URL')}
                          </span>
                        )}
                        {isDefault && (
                          <span className="text-xs text-muted-foreground bg-muted px-1.5 py-0.5 rounded">
                            {tr('endpoints.default_badge', 'default')}
                          </span>
                        )}
                        <Button
                          type="button"
                          variant="ghost"
                          size="sm"
                          className="h-6 w-6 p-0"
                          onClick={() => setSelectedEndpoint(endpoint)}
                          aria-label={tr('endpoints.edit_endpoint', 'View docs and edit endpoint URL')}
                          title={tr('endpoints.edit_endpoint', 'View docs and edit endpoint URL')}
                        >
                          <Pencil className="h-4 w-4 text-muted-foreground hover:text-foreground" />
                        </Button>
                      </div>
                    </div>
                    <p className="text-xs text-muted-foreground font-mono break-all">
                      {hasCustomURL ? endpointUrls[endpoint.name] : endpoint.path}
                    </p>
                  </div>
                </FormItem>
              )}
            />
          );
        })}
      </div>

      {endpointError && <div className="text-sm text-destructive">{endpointError as string}</div>}
    </div>
  );
};
