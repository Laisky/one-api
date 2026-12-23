import { fireEvent, render, screen } from '@testing-library/react';
import { useForm } from 'react-hook-form';
import { afterEach, describe, expect, it } from 'vitest';

import { TooltipProvider } from '@/components/ui/tooltip';
import { buildChannelSubmitPayload } from '../../helpers';
import { channelSchema, type ChannelForm, type ChannelFormInput } from '../../schemas';
import { ChannelSpecificConfig } from '../ChannelSpecificConfig';

/** tr renders the fallback string. */
const tr = (_key: string, defaultValue: string) => defaultValue;

const uuid = '018f0000-0000-7000-8000-000000009703';
let submitted: () => Record<string, unknown>;

/** Harness renders the OpenAI channel section and exposes the config an edit would submit. */
const Harness = ({ stored = false, channelUUID, type = 1 }: { stored?: boolean; channelUUID?: string; type?: number }) => {
  const form = useForm<ChannelFormInput, unknown, ChannelForm>({
    defaultValues: { name: 'c', type, models: [], groups: ['default'], config: { region: 'r1' } },
  });
  submitted = () => {
    const data = channelSchema.parse(form.getValues());
    return JSON.parse(buildChannelSubmitPayload(data, { isEdit: true, watchType: type, watchConfig: data.config }).config);
  };
  return (
    <TooltipProvider>
      <ChannelSpecificConfig
        form={form}
        normalizedChannelType={type}
        defaultBaseURL=""
        baseURLEditable
        channelUUID={channelUUID}
        liveWebhookSecretStored={stored}
        tr={tr}
      />
    </TooltipProvider>
  );
};

describe('ChannelSpecificConfig GPT-Live webhook', () => {
  afterEach(() => window.localStorage.clear());

  it('shows the public webhook URL of a saved channel', () => {
    const { unmount } = render(<Harness channelUUID={uuid} />);
    expect(screen.getByText(`${window.location.origin}/v1/live/webhooks/${uuid}`)).toBeInTheDocument();
    unmount();
    window.localStorage.setItem('status', JSON.stringify({ server_address: 'https://api.example.com/' }));
    render(<Harness channelUUID={uuid} />);
    expect(screen.getByText(`https://api.example.com/v1/live/webhooks/${uuid}`)).toBeInTheDocument();
  });

  it('explains that a new channel gets its URL after it is created', () => {
    render(<Harness />);
    expect(screen.getByText(/Create the channel first/)).toBeInTheDocument();
    expect(screen.queryByText(/\/v1\/live\/webhooks\//)).not.toBeInTheDocument();
  });

  it('keeps a stored secret that is not edited, and never displays it', () => {
    render(<Harness stored channelUUID={uuid} />);
    const field = screen.getByPlaceholderText('A secret is stored; leave empty to keep it');
    expect(field).toHaveAttribute('type', 'password');
    expect(field).toHaveValue('');
    expect(submitted()).toMatchObject({ region: 'r1' });
    expect(submitted()).not.toHaveProperty('live_webhook_secret');
    fireEvent.change(field, { target: { value: 'whsec_new' } });
    expect(submitted()).toMatchObject({ live_webhook_secret: 'whsec_new' });
    fireEvent.change(field, { target: { value: '  ' } });
    expect(submitted()).not.toHaveProperty('live_webhook_secret');
  });

  it('removes a stored secret only on an explicit action that can be taken back', () => {
    render(<Harness stored channelUUID={uuid} />);
    fireEvent.click(screen.getByRole('button', { name: 'Remove secret' }));
    expect(screen.getByText(/The stored secret is removed when you save/)).toBeInTheDocument();
    expect(submitted()).toHaveProperty('live_webhook_secret', null);
    fireEvent.click(screen.getByRole('button', { name: 'Keep secret' }));
    expect(submitted()).not.toHaveProperty('live_webhook_secret');
  });

  it('offers no removal without a stored secret and no section for other channel types', () => {
    const { unmount } = render(<Harness channelUUID={uuid} />);
    expect(screen.queryByRole('button', { name: 'Remove secret' })).not.toBeInTheDocument();
    unmount();
    render(<Harness channelUUID={uuid} type={3} />);
    expect(screen.queryByText('Webhook Signing Secret')).not.toBeInTheDocument();
  });
});
