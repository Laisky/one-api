import { Button } from '@/components/ui/button';
import { CopyButton } from '@/components/ui/copy-button';
import { FormControl, FormField, FormItem, FormMessage } from '@/components/ui/form';
import { Input } from '@/components/ui/input';
import { publicServerAddress } from '@/lib/server-address';
import type { ChannelFormMethods } from '../schemas';
import { LabelWithHelp } from './LabelWithHelp';

interface ChannelLiveWebhookProps {
  form: ChannelFormMethods;
  /** The saved channel's UUID, which is part of its webhook URL; undefined while creating one. */
  channelUUID?: string;
  /** Whether the server stores a signing secret. It never returns the secret itself. */
  secretStored: boolean;
  tr: (key: string, defaultValue: string, options?: Record<string, unknown>) => string;
}

/**
 * ChannelLiveWebhook edits the signing secret of the OpenAI webhook that announces GPT-Live
 * Instant Connect sessions and shows the URL to register. The secret is write-only: an empty field
 * keeps the stored one, and removing it is an explicit action (the form value null).
 */
export const ChannelLiveWebhook = ({ form, channelUUID, secretStored, tr }: ChannelLiveWebhookProps) => {
  const webhookURL = channelUUID ? `${publicServerAddress()}/v1/live/webhooks/${channelUUID}` : '';

  return (
    <div className="space-y-4 p-4 border rounded-lg bg-info-muted/50">
      <div className="space-y-1">
        <h4 className="font-medium text-info-foreground">{tr('live_webhook.heading', 'GPT-Live Instant Connect (optional)')}</h4>
        <p className="text-xs text-muted-foreground">
          {tr(
            'live_webhook.description',
            'Instant Connect tickets (POST /v1/live/connections) are refused until a signed OpenAI webhook reaches this gateway, because only the webhook reports the sessions they start. Other GPT-Live sessions do not need it.'
          )}
        </p>
      </div>
      <div className="space-y-2">
        <span className="text-sm font-medium">{tr('live_webhook.url_label', 'Webhook URL')}</span>
        {webhookURL ? (
          <div className="flex items-center gap-2">
            <code className="min-w-0 flex-1 break-all rounded bg-muted px-2 py-1 text-xs">{webhookURL}</code>
            <CopyButton text={webhookURL} label={tr('live_webhook.copy_url', 'Copy webhook URL')} />
          </div>
        ) : (
          <p className="text-xs text-muted-foreground">
            {tr('live_webhook.url_after_create', 'Create the channel first, then open it again to get its webhook URL.')}
          </p>
        )}
        <p className="text-xs text-muted-foreground">
          {tr(
            'live_webhook.url_help',
            'In the OpenAI project of this API key, create a webhook with this URL for the live.transport.connected event. Save its signing secret here, then send a test event from the OpenAI dashboard.'
          )}
        </p>
      </div>
      <FormField
        control={form.control}
        name="config.live_webhook_secret"
        render={({ field }) => {
          const removing = secretStored && field.value === null;
          return (
            <FormItem>
              <LabelWithHelp
                label={tr('live_webhook.secret_label', 'Webhook Signing Secret')}
                help={tr(
                  'live_webhook.secret_help',
                  'The secret that OpenAI shows once when the webhook is created (whsec_...). It is stored write-only. A new secret must be confirmed by a new test event.'
                )}
              />
              <div className="flex items-center gap-2">
                <FormControl>
                  <Input
                    type="password"
                    autoComplete="new-password"
                    placeholder={
                      secretStored && !removing
                        ? tr('live_webhook.secret_stored_placeholder', 'A secret is stored; leave empty to keep it')
                        : 'whsec_...'
                    }
                    {...field}
                    value={field.value ?? ''}
                  />
                </FormControl>
                {secretStored && (
                  <Button type="button" variant="outline" onClick={() => field.onChange(removing ? '' : null)}>
                    {removing ? tr('live_webhook.keep_secret', 'Keep secret') : tr('live_webhook.remove_secret', 'Remove secret')}
                  </Button>
                )}
              </div>
              {removing && (
                <p role="status" className="text-xs text-warning-foreground">
                  {tr(
                    'live_webhook.removing_note',
                    'The stored secret is removed when you save. Sessions started from tickets that are still valid can then no longer be billed, so wait until they have expired.'
                  )}
                </p>
              )}
              <FormMessage />
            </FormItem>
          );
        }}
      />
    </div>
  );
};
