import { fireEvent, render, screen } from '@testing-library/react';
import { useForm } from 'react-hook-form';
import { describe, expect, it } from 'vitest';

import { TooltipProvider } from '@/components/ui/tooltip';
import type { ChannelForm, ChannelFormInput } from '../../schemas';
import { ChannelSpecificConfig } from '../ChannelSpecificConfig';

/** tr renders the fallback string. */
const tr = (_key: string, defaultValue: string) => defaultValue;

let lastConfig: Record<string, unknown> | undefined;

/** Harness renders the Azure channel config with the given stored config and records config changes. */
const Harness = ({ config }: { config: Record<string, unknown> }) => {
  const form = useForm<ChannelFormInput, unknown, ChannelForm>({
    defaultValues: { name: 'c', type: 3, other: '2024-10-21', models: [], groups: ['default'], config },
  });
  lastConfig = form.watch('config') as Record<string, unknown> | undefined;
  return (
    <TooltipProvider>
      <ChannelSpecificConfig form={form} normalizedChannelType={3} defaultBaseURL="" baseURLEditable tr={tr} />
    </TooltipProvider>
  );
};

describe('ChannelSpecificConfig Azure Speech endpoint', () => {
  it('keeps an existing Azure channel unchanged, with an empty optional Speech endpoint', () => {
    render(<Harness config={{}} />);
    expect(screen.getByText('Azure OpenAI Configuration')).toBeInTheDocument();
    expect(screen.getByText('Azure OpenAI Endpoint *')).toBeInTheDocument();
    expect(screen.getByDisplayValue('2024-10-21')).toBeInTheDocument();
    const speech = screen.getByPlaceholderText('https://your-resource.cognitiveservices.azure.com');
    expect(speech).toHaveValue('');
    expect(speech).not.toBeRequired();
    expect(screen.getByText('Azure Speech Endpoint (optional)')).toBeInTheDocument();
  });

  it('shows and edits a stored Speech endpoint next to the API version', () => {
    render(<Harness config={{ azure_speech_endpoint: 'https://res.cognitiveservices.azure.com' }} />);
    const speech = screen.getByDisplayValue('https://res.cognitiveservices.azure.com');
    expect(screen.getByDisplayValue('2024-10-21')).toBeInTheDocument();
    fireEvent.change(speech, { target: { value: 'https://eastus.tts.speech.microsoft.com' } });
    expect(lastConfig?.azure_speech_endpoint).toBe('https://eastus.tts.speech.microsoft.com');
  });
});
