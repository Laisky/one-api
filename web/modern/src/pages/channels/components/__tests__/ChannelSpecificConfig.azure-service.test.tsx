import { render, screen } from '@testing-library/react';
import { useForm } from 'react-hook-form';
import { describe, expect, it } from 'vitest';

import { TooltipProvider } from '@/components/ui/tooltip';
import type { ChannelForm, ChannelFormInput } from '../../schemas';
import { ChannelSpecificConfig } from '../ChannelSpecificConfig';

/** tr renders the fallback string with simple interpolation. */
const tr = (_key: string, defaultValue: string, options?: Record<string, unknown>) => {
  let value = defaultValue;
  for (const [k, v] of Object.entries(options ?? {})) {
    value = value.replace(`{{${k}}}`, String(v));
  }
  return value;
};

/** Harness renders the Azure channel config with the given stored azure_service. */
const Harness = ({ service }: { service?: string }) => {
  const form = useForm<ChannelFormInput, unknown, ChannelForm>({
    defaultValues: {
      name: 'c',
      type: 3,
      other: '2024-10-21',
      models: [],
      groups: ['default'],
      config: service === undefined ? {} : { azure_service: service },
    },
  });
  return (
    <TooltipProvider>
      <ChannelSpecificConfig form={form} normalizedChannelType={3} defaultBaseURL="" baseURLEditable tr={tr} />
    </TooltipProvider>
  );
};

describe('ChannelSpecificConfig Azure service', () => {
  it('keeps an existing Azure channel on Azure OpenAI with its API version', () => {
    render(<Harness />);
    expect(screen.getByText('Azure OpenAI Configuration')).toBeInTheDocument();
    expect(screen.getByRole('combobox', { name: 'Azure Service' })).toHaveTextContent('Azure OpenAI / Foundry');
    expect(screen.getByDisplayValue('2024-10-21')).toBeInTheDocument();
    expect(screen.getByText('Azure OpenAI Endpoint *')).toBeInTheDocument();
  });

  it('shows the Speech endpoint and mapping guidance on an Azure Speech instance', () => {
    render(<Harness service="speech" />);
    expect(screen.getByText('Azure Speech Configuration')).toBeInTheDocument();
    expect(screen.getByRole('combobox', { name: 'Azure Service' })).toHaveTextContent('Azure Speech (text-to-speech only)');
    expect(screen.getByText('Azure Speech Endpoint *')).toBeInTheDocument();
    expect(screen.getByText(/azure-speech-openai or azure-speech-openai-hd/)).toBeInTheDocument();
    expect(screen.queryByDisplayValue('2024-10-21')).not.toBeInTheDocument();
  });

  it('shows an unknown stored service as is instead of presenting it as Azure OpenAI', () => {
    render(<Harness service="speach" />);
    expect(screen.getByRole('combobox', { name: 'Azure Service' })).toHaveTextContent('Unknown: speach (this channel is refused)');
  });
});
