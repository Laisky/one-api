import { FormControl, FormField, FormItem, FormMessage } from '@/components/ui/form';
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from '@/components/ui/select';
import { AZURE_SERVICE_SPEECH } from '../azureService';
import type { ChannelFormMethods } from '../schemas';
import { LabelWithHelp } from './LabelWithHelp';

/**
 * AZURE_SERVICE_FOUNDRY_OPTION is the select's value for Azure OpenAI / Foundry. The stored value
 * is an absent or empty azure_service, which a Radix select cannot use as an item value.
 */
const AZURE_SERVICE_FOUNDRY_OPTION = 'foundry';

interface AzureServiceFieldProps {
  form: ChannelFormMethods;
  tr: (key: string, defaultValue: string, options?: Record<string, unknown>) => string;
}

/**
 * AzureServiceField lets an admin choose which Azure service one Azure channel instance talks to.
 * Azure OpenAI / Foundry stores no azure_service, so existing channels keep their behaviour; Azure
 * Speech stores "speech". A stored value the editor does not know is shown as is, so a save never
 * silently turns a refused channel into an Azure OpenAI one.
 */
export const AzureServiceField = ({ form, tr }: AzureServiceFieldProps) => (
  <FormField
    control={form.control}
    name="config.azure_service"
    render={({ field }) => {
      const stored = typeof field.value === 'string' ? field.value : '';
      const known = stored === '' || stored === AZURE_SERVICE_SPEECH;
      const selected = stored === '' ? AZURE_SERVICE_FOUNDRY_OPTION : stored;
      return (
        <FormItem>
          <LabelWithHelp
            label={tr('azure.service.label', 'Azure Service')}
            help={tr(
              'azure.service.help',
              'Azure OpenAI / Foundry serves chat, embeddings, images and audio through deployments. Azure Speech serves only text-to-speech (/v1/audio/speech) through a Speech resource. Use a second Azure channel for a mixed workload.'
            )}
          />
          <FormControl>
            <Select value={selected} onValueChange={(value) => field.onChange(value === AZURE_SERVICE_FOUNDRY_OPTION ? '' : value)}>
              <SelectTrigger aria-label={tr('azure.service.label', 'Azure Service')}>
                <SelectValue />
              </SelectTrigger>
              <SelectContent>
                <SelectItem value={AZURE_SERVICE_FOUNDRY_OPTION}>
                  {tr('azure.service.option.foundry', 'Azure OpenAI / Foundry')}
                </SelectItem>
                <SelectItem value={AZURE_SERVICE_SPEECH}>{tr('azure.service.option.speech', 'Azure Speech (text-to-speech only)')}</SelectItem>
                {!known && (
                  <SelectItem value={stored}>
                    {tr('azure.service.option.unknown', 'Unknown: {{value}} (this channel is refused)', { value: stored })}
                  </SelectItem>
                )}
              </SelectContent>
            </Select>
          </FormControl>
          <FormMessage />
        </FormItem>
      );
    }}
  />
);
