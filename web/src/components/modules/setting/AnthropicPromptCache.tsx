'use client';

import { useId } from 'react';
import { useTranslations } from 'next-intl';
import { SettingKey, useSettingList, useSetSetting } from '@/api/endpoints/setting';
import { Switch } from '@/components/ui/switch';
import { toast } from '@/components/common/Toast';

export function AnthropicPromptCache() {
    const t = useTranslations('setting');
    const id = useId();
    const { data: settings, isLoading } = useSettingList();
    const setSetting = useSetSetting();
    const enabled = settings?.find((setting) => setting.key === SettingKey.AnthropicAutoCachingEnabled)?.value !== 'false';

    return (
        <div className="flex items-start justify-between gap-4 rounded-lg border border-border/30 p-3">
            <div className="min-w-0 space-y-1">
                <label htmlFor={id} className="text-sm font-medium">{t('redis.anthropicAutoCaching.label')}</label>
                <p className="text-xs leading-5 text-muted-foreground">{t('redis.anthropicAutoCaching.hint')}</p>
            </div>
            <Switch
                id={id}
                checked={enabled}
                disabled={isLoading || !settings || setSetting.isPending}
                onCheckedChange={(checked) => setSetting.mutate({
                    key: SettingKey.AnthropicAutoCachingEnabled,
                    value: String(checked),
                }, { onSuccess: () => toast.success(t('saved')) })}
            />
        </div>
    );
}
