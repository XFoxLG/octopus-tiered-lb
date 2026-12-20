'use client';

import type { GroupItem } from '@/api/endpoints/group';
import { Sparkles } from 'lucide-react';
import {
    MorphingDialogClose,
    MorphingDialogTitle,
    MorphingDialogDescription,
    useMorphingDialog,
} from '@/components/ui/morphing-dialog';
import { useCreateGroup } from '@/api/endpoints/group';
import { useTranslations } from 'next-intl';
import { GroupEditor } from './Editor';
import { toast } from '@/components/common/Toast';

function buildCreateItems(members: GroupItem[]) {
    const seen = new Set<string>();
    const items: GroupItem[] = [];

    for (const member of members) {
        const modelName = member.model_name.trim();
        const key = `${member.channel_id}-${modelName}`;
        if (!modelName || seen.has(key)) {
            continue;
        }
        seen.add(key);
        items.push({
            ...member,
            model_name: modelName,
            priority: items.length + 1,
            weight: member.weight > 0 ? member.weight : 1,
        });
    }

    return items;
}

export function CreateDialogContent() {
    const { setIsOpen } = useMorphingDialog();
    const createGroup = useCreateGroup();
    const t = useTranslations('group');

    return (
        <div className="relative flex h-full min-h-0 w-full max-w-full flex-1 flex-col 2xl:h-auto">
            <MorphingDialogTitle className="shrink-0">
                <header className="relative mb-5 flex items-start justify-between gap-4">
                    <div className="space-y-3">
                        <div className="inline-flex items-center gap-2 rounded-full border border-primary/15 bg-card px-3 py-1 text-[0.68rem] font-semibold text-primary">
                            <Sparkles className="size-3.5" />
                            {t('create.submit')}
                        </div>
                        <div className="space-y-1">
                            <h2 className="text-2xl font-bold text-card-foreground">
                                {t('create.title')}
                            </h2>
                            <p className="text-sm text-muted-foreground">{t('emptyState.description')}</p>
                        </div>
                    </div>
                    <MorphingDialogClose
                        className="relative right-0 top-0"
                        variants={{
                            initial: { opacity: 0, scale: 0.8 },
                            animate: { opacity: 1, scale: 1 },
                            exit: { opacity: 0, scale: 0.8 },
                        }}
                    />
                </header>
            </MorphingDialogTitle>
            <MorphingDialogDescription className="relative flex flex-1 min-h-0 overflow-hidden">
                <GroupEditor
                    className="flex-1 min-h-0"
                    submitText={t('create.submit')}
                    submittingText={t('create.submitting')}
                    isSubmitting={createGroup.isPending}
                    onSubmit={({ name, category, endpoint_type, endpoint_provider, outbound_format, match_regex, condition, mode, first_token_time_out, attempt_time_out, stream_idle_timeout, request_timeout_seconds, first_visible_recovery_timeout_seconds, relay_retry_count, relay_route_retries, stream_keepalive_enabled, assistant_prefill_compat, forward_mode, hedge_enabled, hedge_delay_ms, session_keep_time, reasoning_buffer_strategy, default_reasoning_effort, reasoning_force_override, param_override, custom_header, members }) => {
                        const items = buildCreateItems(members.map((member) => ({
                            channel_id: member.channel_id,
                            model_name: member.name,
                            priority: 0,
                            weight: member.weight ?? 1,
                            relay_retry_count_override: member.relayRetryCountOverride ?? null,
                        })));

                        createGroup.mutate(
                            {
                                name,
                                category: category?.trim() ?? '',
                                endpoint_type: endpoint_type ?? 'chat',
                                endpoint_provider: endpoint_provider ?? '',
                                outbound_format: outbound_format ?? '',
                                mode,
                                match_regex: match_regex ?? '',
                                condition: condition.trim(),
                                first_token_time_out: first_token_time_out ?? 0,
                                attempt_time_out: attempt_time_out ?? 0,
                                stream_idle_timeout: stream_idle_timeout ?? 0,
                                request_timeout_seconds: request_timeout_seconds ?? 0,
                                first_visible_recovery_timeout_seconds: first_visible_recovery_timeout_seconds ?? null,
                                relay_retry_count: relay_retry_count ?? -1,
                                relay_route_retries: relay_route_retries ?? -1,
                                stream_keepalive_enabled: stream_keepalive_enabled ?? false,
                                assistant_prefill_compat: assistant_prefill_compat ?? false,
                                forward_mode: forward_mode ?? 'inherit',
                                hedge_enabled: hedge_enabled ?? false,
                                hedge_delay_ms: hedge_delay_ms ?? 300,
                                session_keep_time: session_keep_time ?? 0,
                                reasoning_buffer_strategy: reasoning_buffer_strategy ?? '',
                                default_reasoning_effort: default_reasoning_effort ?? '',
                                reasoning_force_override: reasoning_force_override ?? false,
                                param_override: param_override ?? '',
                                custom_header: custom_header ?? [],
                                items,
                            },
                            {
                                onSuccess: () => setIsOpen(false),
                                onError: (error) => toast.error(t('toast.createFailed'), { description: error.message }),
                            }
                        );
                    }}
                />
            </MorphingDialogDescription>
        </div>
    );
}
