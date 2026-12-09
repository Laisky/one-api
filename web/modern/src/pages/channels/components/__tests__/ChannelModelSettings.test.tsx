import { render, screen } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { useEffect } from 'react';
import { useForm } from 'react-hook-form';
import { describe, expect, it, vi } from 'vitest';

import { TooltipProvider } from '@/components/ui/tooltip';
import type { ChannelDefaultModelsStatus } from '../../hooks/channelModelCatalogs';
import type { ChannelForm, ChannelFormInput, ChannelFormMethods } from '../../schemas';
import { ChannelModelSettings } from '../ChannelModelSettings';

/**
 * tr returns the default translation value for test rendering.
 * @param _key - i18n key (unused in tests).
 * @param defaultValue - fallback string to render.
 * @returns The fallback translation value.
 */
const tr = (_key: string, defaultValue: string, options?: Record<string, unknown>) => {
  let value = defaultValue;
  if (options) {
    for (const [optionKey, optionValue] of Object.entries(options)) {
      value = value.replace(`{{${optionKey}}}`, String(optionValue));
    }
  }
  return value;
};

const baseDefaults: ChannelForm = {
  name: 'Test Channel',
  type: 1,
  key: '',
  base_url: '',
  other: '',
  models: [],
  hidden_models: [],
  model_mapping: '',
  model_configs: '',
  tooling: '',
  system_prompt: '',
  groups: ['default'],
  priority: 0,
  weight: 0,
  ratelimit: 0,
  config: {
    region: '',
    ak: '',
    sk: '',
    user_id: '',
    vertex_ai_project_id: '',
    vertex_ai_adc: '',
    auth_type: 'personal_access_token',
    api_format: 'chat_completion',
    supported_endpoints: [],
    mcp_tool_blacklist: [],
    custom_headers: {},
  },
  inference_profile_arn_map: '',
};

/**
 * TestHarnessProps defines inputs for the test harness component.
 */
interface TestHarnessProps {
  defaultPricing: string;
  onReady: (form: ChannelFormMethods) => void;
  defaultValues?: Partial<ChannelForm>;
  availableModels?: { id: string; name: string }[];
  defaultModels?: string[];
  defaultModelsStatus?: ChannelDefaultModelsStatus;
  onRetryDefaultModels?: () => Promise<void>;
  notify?: (options: any) => void;
}

/**
 * TestHarness wires react-hook-form into ChannelModelSettings for testing.
 * @param defaultPricing - the default pricing string to inject.
 * @param onReady - callback to expose the form instance.
 * @returns The rendered ChannelModelSettings component.
 */
const TestHarness = ({
  defaultPricing,
  onReady,
  defaultValues,
  availableModels = [],
  defaultModels = [],
  defaultModelsStatus = 'ready',
  onRetryDefaultModels = async () => {},
  notify = vi.fn(),
}: TestHarnessProps) => {
  const form = useForm<ChannelFormInput, unknown, ChannelForm>({
    defaultValues: {
      ...baseDefaults,
      ...defaultValues,
      config: {
        ...baseDefaults.config,
        ...(defaultValues?.config || {}),
      },
    },
  });

  useEffect(() => {
    onReady(form);
  }, [form, onReady]);

  return (
    <TooltipProvider>
      <ChannelModelSettings
        form={form}
        availableModels={availableModels}
        defaultModels={defaultModels}
        defaultModelsStatus={defaultModelsStatus}
        onRetryDefaultModels={onRetryDefaultModels}
        defaultPricing={defaultPricing}
        tr={tr}
        notify={notify}
      />
    </TooltipProvider>
  );
};

describe('ChannelModelSettings', () => {
  it('loads default model configs into the form', async () => {
    const user = userEvent.setup();
    let formRef: ChannelFormMethods | null = null;

    render(
      <TestHarness
        defaultPricing='{"gpt-4": {"ratio": 1}}'
        onReady={(form) => {
          formRef = form;
        }}
      />
    );

    const button = screen.getByRole('button', { name: 'Load Default' });
    await user.click(button);

    expect(formRef!.getValues('model_configs')).toBe('{"gpt-4": {"ratio": 1}}');
  });

  it('shows non-blocking hidden-model warnings', () => {
    render(
      <TestHarness
        defaultPricing=""
        onReady={() => {}}
        defaultValues={{
          models: ['public-alias'],
          hidden_models: ['missing-model', 'public-alias'],
          model_mapping: '{"public-alias":"hidden-upstream"}',
        }}
        availableModels={[
          { id: 'public-alias', name: 'public-alias' },
          { id: 'missing-model', name: 'missing-model' },
        ]}
        defaultModels={['public-alias']}
      />
    );

    expect(screen.getByText('These hidden models are not currently supported by the channel: missing-model')).toBeInTheDocument();
    expect(
      screen.getByText('These hidden models are used as Model Mapping sources, so the public aliases will become unreachable: public-alias')
    ).toBeInTheDocument();
  });

  it('warns when Model Mapping keys are not listed in Supported Models', () => {
    render(
      <TestHarness
        defaultPricing=""
        onReady={() => {}}
        defaultValues={{
          models: ['public-alias'],
          model_mapping: '{"ghost-alias":"gpt-4o","public-alias":"gpt-4o"}',
        }}
        availableModels={[{ id: 'public-alias', name: 'public-alias' }]}
        defaultModels={['public-alias']}
      />
    );

    expect(
      screen.getByText('These mapping keys are not in Supported Models, so requests to these aliases will be rejected: ghost-alias')
    ).toBeInTheDocument();
  });

  it('flags invalid Model Mapping JSON with a destructive banner', () => {
    render(
      <TestHarness
        defaultPricing=""
        onReady={() => {}}
        defaultValues={{
          models: ['public-alias'],
          model_mapping: '{"oops":',
        }}
        availableModels={[{ id: 'public-alias', name: 'public-alias' }]}
      />
    );

    expect(screen.getByText(/Model Mapping JSON is invalid:/)).toBeInTheDocument();
    // Ensure the "unreachable keys" warning is suppressed while JSON is broken.
    expect(screen.queryByText(/are not in Supported Models/)).not.toBeInTheDocument();
  });

  it('flags non-object Model Mapping JSON', () => {
    render(
      <TestHarness
        defaultPricing=""
        onReady={() => {}}
        defaultValues={{
          models: ['public-alias'],
          model_mapping: '["not","an","object"]',
        }}
        availableModels={[{ id: 'public-alias', name: 'public-alias' }]}
      />
    );

    expect(screen.getByText('Model Mapping must be a JSON object of the form { "from": "to" }.')).toBeInTheDocument();
  });

  it('flags empty or non-string Model Mapping values as destructive errors', () => {
    render(
      <TestHarness
        defaultPricing=""
        onReady={() => {}}
        defaultValues={{
          models: ['public-alias'],
          model_mapping: '{"public-alias":"","typo": 7}',
        }}
        availableModels={[{ id: 'public-alias', name: 'public-alias' }]}
      />
    );

    expect(screen.getByText('These Model Mapping entries have empty or non-string values: public-alias, typo')).toBeInTheDocument();
    expect(screen.queryByText(/are not in Supported Models/)).not.toBeInTheDocument();
  });

  it('warns when Model Mapping targets are not recognized by the channel', () => {
    render(
      <TestHarness
        defaultPricing=""
        onReady={() => {}}
        defaultValues={{
          models: ['public-alias'],
          model_mapping: '{"public-alias":"ghost-upstream"}',
        }}
        availableModels={[
          { id: 'public-alias', name: 'public-alias' },
          { id: 'gpt-4o', name: 'gpt-4o' },
        ]}
      />
    );

    expect(
      screen.getByText('These mapping targets are not recognized as models for this channel: public-alias → ghost-upstream')
    ).toBeInTheDocument();
  });

  it('does not warn when all Model Mapping keys are in Supported Models', () => {
    render(
      <TestHarness
        defaultPricing=""
        onReady={() => {}}
        defaultValues={{
          models: ['public-alias'],
          model_mapping: '{"public-alias":"gpt-4o"}',
        }}
        availableModels={[{ id: 'public-alias', name: 'public-alias' }]}
        defaultModels={['public-alias']}
      />
    );

    expect(screen.queryByText(/are not in Supported Models/)).not.toBeInTheDocument();
  });

  it('validates Model Mapping source and target casing exactly while keeping hidden-model support folded', () => {
    render(
      <TestHarness
        defaultPricing=""
        onReady={() => {}}
        defaultValues={{
          models: ['Public-Alias'],
          hidden_models: ['public-alias'],
          model_mapping: '{"public-alias":"gpt-4o"}',
        }}
        availableModels={[
          { id: 'Public-Alias', name: 'Public-Alias' },
          { id: 'GPT-4o', name: 'GPT-4o' },
        ]}
      />
    );

    expect(screen.queryByText(/hidden models are not currently supported/)).not.toBeInTheDocument();
    expect(
      screen.getByText('These mapping keys are not in Supported Models, so requests to these aliases will be rejected: public-alias')
    ).toBeInTheDocument();
    expect(
      screen.getByText('These mapping targets are not recognized as models for this channel: public-alias → gpt-4o')
    ).toBeInTheDocument();
  });

  describe('complete catalog versus default suggestions', () => {
    // availableModels is the complete provider catalog; defaultModels the zero-config suggestions.
    const fullCatalog = ['llama-3.1-8b-instant', 'openai/gpt-oss-120b', 'minimaxai/minimax-m2.7'].map((id) => ({ id, name: id }));
    const defaultModels = ['llama-3.1-8b-instant', 'openai/gpt-oss-120b'];

    it('offers the complete catalog while Fill Related and Fill All add only the default suggestions', async () => {
      const user = userEvent.setup();
      let formRef: ChannelFormMethods | null = null;
      render(
        <TestHarness
          defaultPricing=""
          onReady={(form) => {
            formRef = form;
          }}
          defaultValues={{ models: ['custom-alias'] }}
          availableModels={fullCatalog}
          defaultModels={defaultModels}
        />
      );

      expect(screen.getByTitle('minimaxai/minimax-m2.7')).toBeInTheDocument();

      await user.click(screen.getByRole('button', { name: 'Fill Related (2)' }));
      expect(formRef!.getValues('models')).toEqual(['custom-alias', ...defaultModels]);

      formRef!.setValue('models', ['custom-alias']);
      await user.click(screen.getByRole('button', { name: 'Fill All (2)' }));
      expect(formRef!.getValues('models')).toEqual(['custom-alias', ...defaultModels]);
    });

    it('adds nothing and retries while the default suggestions are unavailable', async () => {
      const user = userEvent.setup();
      const notify = vi.fn();
      const onRetryDefaultModels = vi.fn(async () => {});
      let formRef: ChannelFormMethods | null = null;
      render(
        <TestHarness
          defaultPricing=""
          onReady={(form) => {
            formRef = form;
          }}
          defaultValues={{ models: ['custom-alias'] }}
          availableModels={fullCatalog}
          defaultModels={[]}
          defaultModelsStatus="unavailable"
          onRetryDefaultModels={onRetryDefaultModels}
          notify={notify}
        />
      );

      expect(screen.getByRole('alert')).toHaveTextContent('Default model suggestions could not be loaded');
      await user.click(screen.getByRole('button', { name: 'Fill Related (0)' }));
      await user.click(screen.getByRole('button', { name: 'Fill All (0)' }));
      expect(formRef!.getValues('models')).toEqual(['custom-alias']);
      expect(notify).toHaveBeenCalledTimes(2);
      expect(notify).toHaveBeenCalledWith(expect.objectContaining({ type: 'error', title: 'Default models unavailable' }));
      expect(onRetryDefaultModels).toHaveBeenCalledTimes(2);

      await user.click(screen.getByRole('button', { name: 'Retry' }));
      expect(onRetryDefaultModels).toHaveBeenCalledTimes(3);
    });

    it('adds nothing and shows no notice while the default suggestions are loading', async () => {
      const user = userEvent.setup();
      const notify = vi.fn();
      let formRef: ChannelFormMethods | null = null;
      render(
        <TestHarness
          defaultPricing=""
          onReady={(form) => {
            formRef = form;
          }}
          defaultValues={{ models: ['custom-alias'] }}
          availableModels={fullCatalog}
          defaultModels={defaultModels}
          defaultModelsStatus="loading"
          notify={notify}
        />
      );

      expect(screen.queryByRole('alert')).not.toBeInTheDocument();
      await user.click(screen.getByRole('button', { name: 'Fill Related (2)' }));
      expect(formRef!.getValues('models')).toEqual(['custom-alias']);
      expect(notify).not.toHaveBeenCalled();
    });

    it('recognizes an explicitly priced target that is not a default suggestion', () => {
      render(
        <TestHarness
          defaultPricing=""
          onReady={() => {}}
          defaultValues={{ models: ['m2'], model_mapping: '{"m2":"minimaxai/minimax-m2.7"}' }}
          availableModels={fullCatalog}
          defaultModels={defaultModels}
        />
      );

      expect(screen.queryByText(/mapping targets are not recognized/)).not.toBeInTheDocument();
      expect(screen.queryByText(/are not in Supported Models/)).not.toBeInTheDocument();
    });

    it('still flags a genuinely unknown target', () => {
      render(
        <TestHarness
          defaultPricing=""
          onReady={() => {}}
          defaultValues={{ models: ['m2'], model_mapping: '{"m2":"minimaxai/minimax-m2.7-typo"}' }}
          availableModels={fullCatalog}
          defaultModels={defaultModels}
        />
      );

      expect(
        screen.getByText('These mapping targets are not recognized as models for this channel: m2 → minimaxai/minimax-m2.7-typo')
      ).toBeInTheDocument();
    });
  });
});
