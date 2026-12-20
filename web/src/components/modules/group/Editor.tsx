'use client';

import { useCallback, useEffect, useMemo, useState, type FormEvent } from 'react';
import { Check, ChevronDownIcon, Plus, Search, Sparkles, Trash2, Waves, Orbit, SlidersHorizontal, FlaskConical } from 'lucide-react';
import { useTranslations } from 'next-intl';
import { Accordion as AccordionPrimitive } from 'radix-ui';
import { useModelChannelList, type LLMChannel } from '@/api/endpoints/model';
import { Button } from '@/components/ui/button';
import { Field, FieldGroup, FieldLabel } from '@/components/ui/field';
import { Hint } from '@/components/ui/hint';
import { Input } from '@/components/ui/input';
import { Switch } from '@/components/ui/switch';
import { Accordion, AccordionContent, AccordionItem, AccordionTrigger } from '@/components/ui/accordion';
import { cn } from '@/lib/utils';
import { getModelIcon } from '@/lib/model-icons';
import { GroupMode } from '@/api/endpoints/group';
import type { SelectedMember } from './ItemList';
import { MemberList } from './ItemList';
import { CHAT_ENDPOINT_PROVIDER_OPTIONS, OUTBOUND_FORMAT_OPTIONS, matchesGroupName, memberKey, MODE_LABELS, MUSIC_ENDPOINT_PROVIDER_OPTIONS, VIDEO_ENDPOINT_PROVIDER_OPTIONS, IMAGE_ENDPOINT_PROVIDER_OPTIONS, AUDIO_SPEECH_ENDPOINT_PROVIDER_OPTIONS, ENDPOINT_TYPE_OPTIONS, filterEnabledModelChannels, groupEditorCapabilities, hasEmbeddingProtocolConflict, normalizeEndpointProvider, normalizeEndpointType, normalizeOutboundFormat, normalizeKey } from './utils';
import { Tooltip, TooltipContent, TooltipProvider, TooltipTrigger } from '@/components/animate-ui/components/animate/tooltip';
import { HelpCircle } from 'lucide-react';



export type GroupEditorValues = {
    name: string;
    category?: string;
    endpoint_type: string;
    endpoint_provider?: string;
    outbound_format?: string;
    match_regex: string;
    condition: string;
    mode: GroupMode;
    first_token_time_out: number;
    attempt_time_out: number;
    stream_idle_timeout: number;
    request_timeout_seconds?: number;
    first_visible_recovery_timeout_seconds?: number | null;
    relay_retry_count?: number;
    relay_route_retries?: number;
    stream_keepalive_enabled?: boolean;
    assistant_prefill_compat?: boolean;
    forward_mode?: 'inherit' | 'convert' | 'passthrough' | 'raw';
    hedge_enabled: boolean;
    hedge_delay_ms: number;
    session_keep_time: number;
    reasoning_buffer_strategy?: string; // "" | "buffer" | "immediate"
    default_reasoning_effort?: string; // "" | auto | minimal | low | medium | high | xhigh | max
    reasoning_force_override?: boolean;
    param_override?: string; // JSON object string
    custom_header?: { header_key: string; header_value: string }[];
    members: SelectedMember[];
};

function dedupeSelectedMembers(members: SelectedMember[]) {
    const seen = new Set<string>();
    const deduped: SelectedMember[] = [];

    for (const member of members) {
        const key = memberKey(member);
        if (seen.has(key)) {
            continue;
        }
        seen.add(key);
        deduped.push({ ...member, id: key, weight: member.weight ?? 1 });
    }

    return deduped;
}

function ModelPickerSection({
    modelChannels,
    selectedMembers,
    onAdd,
    onAutoAdd,
    autoAddDisabled,
}: {
    modelChannels: LLMChannel[];
    selectedMembers: SelectedMember[];
    onAdd: (channel: LLMChannel) => void;
    onAutoAdd: () => void;
    autoAddDisabled: boolean;
}) {
    const t = useTranslations('group');
    const [searchKeyword, setSearchKeyword] = useState('');

    const selectedKeys = useMemo(() => new Set(selectedMembers.map(memberKey)), [selectedMembers]);
    const normalizedSearch = searchKeyword.trim().toLowerCase();

    const channels = useMemo(() => {
        const byId = new Map<number, { id: number; name: string; models: LLMChannel[] }>();
        modelChannels.forEach((mc) => {
            const existing = byId.get(mc.channel_id);
            if (existing) existing.models.push(mc);
            else byId.set(mc.channel_id, { id: mc.channel_id, name: mc.channel_name, models: [mc] });
        });

        return Array.from(byId.values())
            .map((c) => ({ ...c, models: [...c.models].sort((a, b) => a.name.localeCompare(b.name)) }))
            .sort((a, b) => a.id - b.id);
    }, [modelChannels]);

    const filteredChannels = useMemo(() => {
        if (!normalizedSearch) return channels;
        return channels.reduce<typeof channels>((acc, channel) => {
            if (channel.name.toLowerCase().includes(normalizedSearch)) {
                acc.push(channel);
                return acc;
            }

            const models = channel.models.filter((model) => model.name.toLowerCase().includes(normalizedSearch));
            if (models.length > 0) acc.push({ ...channel, models });
            return acc;
        }, []);
    }, [channels, normalizedSearch]);

    return (
        <div className="flex min-h-[22rem] flex-col rounded-lg border border-border/30 bg-card shadow-sm 2xl:min-h-0">
            <div className="grid grid-cols-[minmax(0,1fr)_auto] items-center gap-3 border-b border-border/20 px-4 py-3">
                    <div className="min-w-0">
                    <div className="inline-flex items-center gap-2 rounded-full border border-border/25 bg-card px-2.5 py-1 text-[0.68rem] font-semibold text-muted-foreground">
                        <Orbit className="size-3.5" />
                        {t('form.addItem')}
                    </div>
                </div>

                <button
                    type="button"
                    onClick={onAutoAdd}
                    className={cn(
                        'justify-self-end shrink-0 flex items-center gap-1 rounded-md px-3 py-1.5 text-xs font-medium transition-colors',
                        autoAddDisabled
                            ? 'cursor-not-allowed text-muted-foreground/50'
                            : 'bg-card text-muted-foreground hover:bg-card hover:text-foreground'
                    )}
                    disabled={autoAddDisabled}
                    title={t('form.autoAdd')}
                >
                    <Sparkles className="size-3.5" />
                    <span>{t('form.autoAdd')}</span>
                </button>
            </div>

            <div className="border-b border-border/15 px-4 py-3">
                <div className="relative w-full">
                    <Search className="pointer-events-none absolute left-2 top-1/2 size-3.5 -translate-y-1/2 text-muted-foreground" />
                    <Input
                        value={searchKeyword}
                        onChange={(event) => setSearchKeyword(event.target.value)}
                        className="h-9 rounded-lg border-border/35 bg-card pl-8 pr-3 text-sm focus-visible:border-ring focus-visible:ring-2 focus-visible:ring-ring/20"
                        aria-label={t('form.searchAriaLabel')}
                    />
                </div>
            </div>

            <div className="flex-1 min-h-0 max-h-[28rem] overflow-y-auto p-3 2xl:max-h-none">
                <Accordion type="multiple" className="w-full space-y-2">
                    {filteredChannels.map((channel) => {
                        const total = channel.models.length;
                        const selectedCount = channel.models.reduce(
                            (acc, m) => acc + (selectedKeys.has(memberKey(m)) ? 1 : 0),
                            0
                        );
                        const available = total - selectedCount;

                        return (
                            <AccordionItem key={channel.id} value={`channel-${channel.id}`}>
                                <AccordionPrimitive.Header className="sticky top-0 z-10 flex overflow-hidden rounded-lg border border-border/25 bg-card px-3">
                                    <AccordionPrimitive.Trigger className="flex min-w-0 flex-1 items-center gap-4 py-3.5 text-left text-sm transition-all outline-none focus-visible:ring-[3px] disabled:pointer-events-none disabled:opacity-50 [&[data-state=open]>svg]:rotate-180">
                                        <span className="truncate">{channel.name}</span>
                                        <span className="text-xs text-muted-foreground shrink-0">
                                            {available}/{total}
                                        </span>
                                        <ChevronDownIcon className="text-muted-foreground pointer-events-none size-4 shrink-0 transition-transform duration-200" />
                                    </AccordionPrimitive.Trigger>
                                </AccordionPrimitive.Header>
                                <AccordionContent className="px-1 pt-2">
                                    <div className="flex flex-col gap-1.5">
                                        {channel.models.map((m) => {
                                            const isSelected = selectedKeys.has(memberKey(m));
                                            const { Avatar } = getModelIcon(m.name);
                                            return (
                                                <button
                                                    key={memberKey(m)}
                                                    type="button"
                                                    onClick={() => !isSelected && onAdd(m)}
                                                    disabled={isSelected}
                                                    className={cn(
                                                        'w-full flex items-center justify-between gap-2 rounded-lg border border-border/30 bg-card px-3 py-2.5 text-left transition-[transform,border-color,background-color,box-shadow] duration-300',
                                                        isSelected ? 'cursor-not-allowed opacity-60' : 'hover:-translate-y-0.5 hover:border-primary/18 hover:bg-card'
                                                    )}
                                                >
                                                    <span className="flex items-center gap-2 min-w-0">
                                                        <Avatar size={16} />
                                                        <span className="text-sm font-medium truncate">{m.name}</span>
                                                    </span>

                                                    <span className="shrink-0 text-muted-foreground">
                                                        {isSelected ? (
                                                            <Check className="size-4 text-primary" />
                                                        ) : (
                                                            <Plus className="size-4" />
                                                        )}
                                                    </span>
                                                </button>
                                            );
                                        })}
                                    </div>
                                </AccordionContent>
                            </AccordionItem>
                        );
                    })}
                </Accordion>
            </div>
        </div>
    );
}

function SortSection({
    members,
    onReorder,
    onRemove,
    onWeightChange,
    onRetryOverrideChange,
    removingIds,
    showWeight,
    showRetryOverride,
    onClear,
}: {
    members: SelectedMember[];
    onReorder: (members: SelectedMember[]) => void;
    onRemove: (id: string) => void;
    onWeightChange: (id: string, weight: number) => void;
    onRetryOverrideChange: (id: string, value: number | null) => void;
    removingIds: Set<string>;
    showWeight: boolean;
    showRetryOverride: boolean;
    onClear: () => void;
}) {
    const t = useTranslations('group');

    return (
        <div className="flex min-h-[28rem] flex-col rounded-lg border border-border/30 bg-card 2xl:min-h-0">
            <div className="flex items-center justify-between border-b border-border/20 px-4 py-3">
                <span className="inline-flex items-center gap-2 text-sm font-medium text-foreground">
                    <FlaskConical className="size-4 text-primary" />
                    {t('form.items')}
                    {members.length > 0 && (
                        <span className="ml-1.5 text-xs text-muted-foreground font-normal">
                            ({members.length})
                        </span>
                    )}
                </span>
                <button
                    type="button"
                    onClick={onClear}
                    disabled={members.length === 0}
                    className={cn(
                        'flex items-center gap-1 rounded-md px-3 py-1.5 text-xs font-medium transition-colors',
                        members.length === 0
                            ? 'cursor-not-allowed text-muted-foreground/50'
                            : 'bg-card text-muted-foreground hover:bg-card hover:text-foreground'
                    )}
                    title={t('form.clear')}
                >
                    <Trash2 className="size-3.5" />
                    <span>{t('form.clear')}</span>
                </button>
            </div>

            <div className="flex-1 min-h-0">
                <MemberList
                    members={members}
                    onReorder={onReorder}
                    onRemove={onRemove}
                    onWeightChange={onWeightChange}
                    onRetryOverrideChange={onRetryOverrideChange}
                    removingIds={removingIds}
                    showWeight={showWeight}
                    showRetryOverride={showRetryOverride}
                    showConfirmDelete={false}
                />
            </div>
        </div>
    );
}

export function GroupEditor({
    initial,
    submitText,
    submittingText,
    isSubmitting,
    onSubmit,
    onCancel,
    onDraftChange,
    className,
}: {
    initial?: Partial<GroupEditorValues>;
    submitText: string;
    submittingText: string;
    isSubmitting: boolean;
    onSubmit: (values: GroupEditorValues) => void;
    onCancel?: () => void;
    onDraftChange?: (values: GroupEditorValues) => void;
    className?: string;
}) {
    const t = useTranslations('group');
    const { data: modelChannels = [] } = useModelChannelList();
    const conditionPlaceholder = '[{"key":"model","op":"contains","value":"gpt-4"}]';

    // 添加模型列表只展示启用渠道；已选成员（含禁用渠道的存量成员）不受影响
    const enabledModelChannels = useMemo(
        () => filterEnabledModelChannels(modelChannels),
        [modelChannels]
    );

    const [groupName, setGroupName] = useState(initial?.name ?? '');
    const [groupNameTouched, setGroupNameTouched] = useState(false);
    const [category, setCategory] = useState(initial?.category ?? '');
    const [endpointType, setEndpointType] = useState(normalizeEndpointType(initial?.endpoint_type));
    const [endpointProvider, setEndpointProvider] = useState(normalizeEndpointProvider(initial?.endpoint_provider));
    const [outboundFormat, setOutboundFormat] = useState(normalizeOutboundFormat(initial?.outbound_format));
    const [matchRegex, setMatchRegex] = useState(initial?.match_regex ?? '');
    const [mode, setMode] = useState<GroupMode>((initial?.mode ?? GroupMode.Auto) as GroupMode);
    const [firstTokenTimeOut, setFirstTokenTimeOut] = useState<number>(initial?.first_token_time_out ?? 0);
    const [attemptTimeOut, setAttemptTimeOut] = useState<number>(initial?.attempt_time_out ?? 0);
    const [streamIdleTimeout, setStreamIdleTimeout] = useState<number>(initial?.stream_idle_timeout ?? 0);
    const [requestTimeout, setRequestTimeout] = useState(initial?.request_timeout_seconds ?? 0);
    const [firstVisibleRecoveryTimeout, setFirstVisibleRecoveryTimeout] = useState<number | null>(initial?.first_visible_recovery_timeout_seconds ?? null);
    const [relayRetryCount, setRelayRetryCount] = useState<number>(initial?.relay_retry_count ?? -1);
    const [relayRouteRetries, setRelayRouteRetries] = useState<number>(initial?.relay_route_retries ?? -1);
    const [streamKeepalive, setStreamKeepalive] = useState(initial?.stream_keepalive_enabled ?? false);
    const [assistantPrefill, setAssistantPrefill] = useState(initial?.assistant_prefill_compat ?? false);
    const [forwardMode, setForwardMode] = useState<GroupEditorValues['forward_mode']>(initial?.forward_mode ?? 'inherit');
    const [hedgeEnabled, setHedgeEnabled] = useState<boolean>(initial?.hedge_enabled ?? false);
    const [hedgeDelayMs, setHedgeDelayMs] = useState<number>(Math.min(30000, Math.max(0, initial?.hedge_delay_ms ?? 300)));
    const [sessionKeepTime, setSessionKeepTime] = useState<number>(initial?.session_keep_time ?? 0);
    const [reasoningBufferStrategy, setReasoningBufferStrategy] = useState<string>(initial?.reasoning_buffer_strategy ?? '');
    const [defaultReasoningEffort, setDefaultReasoningEffort] = useState<string>(initial?.default_reasoning_effort ?? '');
    const [reasoningForceOverride, setReasoningForceOverride] = useState<boolean>(initial?.reasoning_force_override ?? false);
    const [paramOverride, setParamOverride] = useState<string>(initial?.param_override ?? '');
    const [customHeaders, setCustomHeaders] = useState<{ header_key: string; header_value: string }[]>(initial?.custom_header ?? []);
    const [condition, setCondition] = useState(initial?.condition ?? '');
    const [selectedMembers, setSelectedMembers] = useState<SelectedMember[]>(dedupeSelectedMembers(initial?.members ?? []));
    const [removingIds, setRemovingIds] = useState<Set<string>>(new Set());
    const [showValidation, setShowValidation] = useState(false);
    const groupKey = normalizeKey(groupName);
    const regexKey = matchRegex.trim();

    const { matchedModelChannels, regexError } = useMemo(() => {
        const parseRegex = (input: string): RegExp => {
            const inlineMatch = input.match(/^\(\?([ism]+)\)(.+)$/);
            if (inlineMatch) {
                const flagMap: Record<string, string> = { i: 'i', s: 's', m: 'm' };
                const flags = inlineMatch[1].split('').map(f => flagMap[f] || '').join('');
                return new RegExp(inlineMatch[2], flags);
            }

            return new RegExp(input);
        };

        if (regexKey) {
            try {
                const re = parseRegex(regexKey);
                return { matchedModelChannels: enabledModelChannels.filter((mc) => re.test(mc.name)), regexError: '' };
            } catch (e) {
                return { matchedModelChannels: [], regexError: (e as Error)?.message ?? 'Invalid regex' };
            }
        }
        if (!groupKey) return { matchedModelChannels: [], regexError: '' };
        return { matchedModelChannels: enabledModelChannels.filter((mc) => matchesGroupName(mc.name, groupKey)), regexError: '' };
    }, [groupKey, regexKey, enabledModelChannels]);

    const handleAddMember = useCallback((channel: LLMChannel) => {
        const key = memberKey(channel);
        setSelectedMembers((prev) => {
            if (prev.some((m) => m.id === key)) return prev;
            return [...prev, { ...channel, id: key, weight: 1 }];
        });
    }, []);

    const autoAddDisabled = useMemo(() => {
        if ((!regexKey && !groupKey) || regexError || matchedModelChannels.length === 0) return true;
        const existing = new Set(selectedMembers.map((m) => m.id));
        return matchedModelChannels.every((mc) => existing.has(memberKey(mc)));
    }, [groupKey, regexKey, regexError, matchedModelChannels, selectedMembers]);

    const handleAutoAdd = useCallback(() => {
        if (matchedModelChannels.length === 0) return;
        setSelectedMembers((prev) => {
            const existing = new Set(prev.map((m) => m.id));
            const toAdd = matchedModelChannels
                .filter((mc) => !existing.has(memberKey(mc)))
                .map((mc) => ({ ...mc, id: memberKey(mc), weight: 1 }));
            return toAdd.length ? dedupeSelectedMembers([...prev, ...toAdd]) : prev;
        });
    }, [matchedModelChannels]);

    const handleWeightChange = useCallback((id: string, weight: number) => {
        setSelectedMembers((prev) => prev.map((m) => m.id === id ? { ...m, weight } : m));
    }, []);

    const handleRetryOverrideChange = useCallback((id: string, value: number | null) => {
        setSelectedMembers((prev) => prev.map((m) => m.id === id ? { ...m, relayRetryCountOverride: value } : m));
    }, []);

    const handleRemoveMember = useCallback((id: string) => {
        setRemovingIds((prev) => new Set(prev).add(id));
        setTimeout(() => {
            setSelectedMembers((prev) => prev.filter((m) => m.id !== id));
            setRemovingIds((prev) => { const n = new Set(prev); n.delete(id); return n; });
        }, 200);
    }, []);

    const handleClearMembers = useCallback(() => {
        setSelectedMembers([]);
        setRemovingIds(new Set());
    }, []);

    const fieldCapabilities = groupEditorCapabilities(endpointType);
    const embeddingProtocolConflict = hasEmbeddingProtocolConflict(endpointType, forwardMode, outboundFormat);
    const supportsOutboundFormat = endpointType === 'chat';
    const hedgeDelayValid = !fieldCapabilities.chat || (hedgeDelayMs >= 0 && hedgeDelayMs <= 30000);
    const recoveryTimeoutValid = firstVisibleRecoveryTimeout === null || (Number.isSafeInteger(firstVisibleRecoveryTimeout) && firstVisibleRecoveryTimeout >= 0 && firstVisibleRecoveryTimeout <= 86400);
    const isValid = groupKey.length > 0 && selectedMembers.length > 0 && !regexError && hedgeDelayValid && recoveryTimeoutValid;

    const draftValues = useMemo<GroupEditorValues>(() => ({
        name: groupName,
        category: category.trim(),
        endpoint_type: endpointType,
        endpoint_provider: endpointProvider,
        outbound_format: outboundFormat,
        match_regex: regexKey,
        mode,
        first_token_time_out: firstTokenTimeOut,
        attempt_time_out: attemptTimeOut,
        stream_idle_timeout: streamIdleTimeout,
        request_timeout_seconds: requestTimeout,
        first_visible_recovery_timeout_seconds: firstVisibleRecoveryTimeout,
        relay_retry_count: relayRetryCount,
        relay_route_retries: relayRouteRetries,
        stream_keepalive_enabled: streamKeepalive,
        assistant_prefill_compat: assistantPrefill,
        forward_mode: forwardMode,
        hedge_enabled: hedgeEnabled,
        hedge_delay_ms: hedgeDelayMs,
        session_keep_time: sessionKeepTime,
        condition,
        reasoning_buffer_strategy: reasoningBufferStrategy,
        default_reasoning_effort: defaultReasoningEffort,
        reasoning_force_override: reasoningForceOverride,
        param_override: paramOverride,
        custom_header: customHeaders.filter((header) => header.header_key.trim() !== ''),
        members: dedupeSelectedMembers(selectedMembers),
    }), [
        assistantPrefill, attemptTimeOut, category, condition, customHeaders,
        defaultReasoningEffort, endpointProvider, endpointType, firstTokenTimeOut, firstVisibleRecoveryTimeout,
        forwardMode, groupName, hedgeDelayMs, hedgeEnabled, mode, outboundFormat,
        paramOverride, reasoningBufferStrategy, reasoningForceOverride,
        regexKey, relayRetryCount, relayRouteRetries, requestTimeout, selectedMembers, sessionKeepTime,
        streamIdleTimeout, streamKeepalive,
    ]);

    useEffect(() => {
        onDraftChange?.(draftValues);
    }, [draftValues, onDraftChange]);

    const handleSubmit = (event: FormEvent<HTMLFormElement>) => {
        event.preventDefault();
        setGroupNameTouched(true);
        setShowValidation(true);
        if (!isValid) return;
        onSubmit(draftValues);
    };


    return (
        <form onSubmit={handleSubmit} className={cn("flex h-full min-h-0 flex-col overflow-hidden 2xl:h-auto", className)}>
            <div className="flex-1 min-h-0 overflow-y-auto pr-1">
                <FieldGroup className="flex flex-col gap-4">
                    <div className="grid gap-4 2xl:grid-cols-[minmax(21rem,0.9fr)_minmax(0,1.55fr)] 2xl:items-stretch">
                        <section className="@container/group-settings flex min-w-0 flex-col gap-3 rounded-xl border border-border/30 bg-card p-3 md:gap-4 md:p-5">
                            <div className="flex flex-wrap items-center justify-between gap-3">
                                <div className="space-y-2">
                                    <div className="inline-flex items-center gap-2 rounded-full border border-primary/14 bg-card px-3 py-1 text-[0.68rem] font-semibold text-primary">
                                        <Waves className="size-3.5" />
                                        {t('form.name')}
                                    </div>
                                    <p className="text-sm text-muted-foreground">{t('emptyState.description')}</p>
                                </div>
                                <div className="inline-flex items-center gap-2 rounded-full border border-border/25 bg-card px-3 py-1 text-xs text-muted-foreground">
                                    <SlidersHorizontal className="size-3.5" />
                                    {t('mode.auto')}
                                </div>
                            </div>

                            <div className="grid min-w-0 grid-cols-1 gap-3 @[28rem]/group-settings:grid-cols-2 md:gap-4 [&>[data-slot=field]]:min-w-0 [&_select]:min-w-0 [&_select]:max-w-full [&_select]:truncate [&_[data-slot=field-label]]:flex-wrap">
                                <Field>
                                    <FieldLabel htmlFor="group-name">{t('form.name')}</FieldLabel>
                                    <Input
                                        id="group-name"
                                        value={groupName}
                                        onChange={(e) => { setGroupName(e.target.value); if (!groupNameTouched) setGroupNameTouched(true); }}
                                        className={cn(
                                            "h-10 rounded-lg text-sm md:h-11",
                                            showValidation && !groupKey && "border-destructive focus-visible:ring-destructive/20"
                                        )}
                                        aria-invalid={showValidation && !groupKey ? true : undefined}
                                    />
                                    {showValidation && !groupKey && (
                                        <p className="mt-1 text-xs text-destructive">{t('form.nameRequired')}</p>
                                    )}
                                </Field>
                                <Field>
                                    <FieldLabel htmlFor="group-category">
                                        {t('form.category')}
                                        <Hint text={t('form.categoryHint')} />
                                    </FieldLabel>
                                    <Input
                                        id="group-category"
                                        value={category}
                                        onChange={(e) => setCategory(e.target.value)}
                                        className="h-10 rounded-lg text-sm md:h-11"
                                        placeholder={t('form.categoryPlaceholder')}
                                    />
                                </Field>
                                <Field>
                                    <FieldLabel htmlFor="group-endpoint-type">
                                        {t('form.endpointType.label')}
                                        <Hint text={t('form.endpointType.hint')} />
                                    </FieldLabel>
                                    <select
                                        id="group-endpoint-type"
                                        value={endpointType}
                                        onChange={(e) => setEndpointType(normalizeEndpointType(e.target.value))}
                                        className="h-10 w-full rounded-lg border border-border/40 bg-card px-3 text-sm shadow-sm transition-[border-color,box-shadow,background-color] duration-300 outline-none hover:border-primary/15 focus-visible:border-ring focus-visible:ring-4 focus-visible:ring-ring/20 md:h-11"
                                    >
                                        {!fieldCapabilities.known && <option value={endpointType}>{endpointType}</option>}
                                        {ENDPOINT_TYPE_OPTIONS.map((option) => (
                                            <option key={option.value} value={option.value}>
                                                {t(option.labelKey)}
                                            </option>
                                        ))}
                                    </select>
                                </Field>
                                {endpointType === 'music_generation' ? (
                                    <Field>
                                        <FieldLabel htmlFor="group-endpoint-provider">
                                            {t('form.endpointProvider.musicLabel')}
                                            <Hint text={t('form.endpointProvider.musicHint')} />
                                        </FieldLabel>
                                        <select
                                            id="group-endpoint-provider"
                                            value={endpointProvider}
                                            onChange={(e) => setEndpointProvider(normalizeEndpointProvider(e.target.value))}
                                            className="h-10 w-full rounded-lg border border-border/40 bg-card px-3 text-sm shadow-sm transition-[border-color,box-shadow,background-color] duration-300 outline-none hover:border-primary/15 focus-visible:border-ring focus-visible:ring-4 focus-visible:ring-ring/20 md:h-11"
                                        >
                                            {MUSIC_ENDPOINT_PROVIDER_OPTIONS.map((option) => (
                                                <option key={option.value || 'auto'} value={option.value}>
                                                    {option.label}
                                                </option>
                                            ))}
                                        </select>
                                    </Field>
                                ) : null}
                                {endpointType === 'chat' ? (
                                    <Field>
                                        <FieldLabel htmlFor="group-endpoint-provider">
                                            {t('form.endpointProvider.chatLabel')}
                                            <Hint text={t('form.endpointProvider.chatHint')} />
                                        </FieldLabel>
                                        <select
                                            id="group-endpoint-provider"
                                            value={endpointProvider}
                                            onChange={(e) => setEndpointProvider(normalizeEndpointProvider(e.target.value))}
                                            className="h-10 w-full rounded-lg border border-border/40 bg-card px-3 text-sm shadow-sm transition-[border-color,box-shadow,background-color] duration-300 outline-none hover:border-primary/15 focus-visible:border-ring focus-visible:ring-4 focus-visible:ring-ring/20 md:h-11"
                                        >
                                            {CHAT_ENDPOINT_PROVIDER_OPTIONS.map((option) => (
                                                <option key={option.value || 'auto'} value={option.value}>
                                                    {option.label}
                                                </option>
                                            ))}
                                        </select>
                                    </Field>
                                ) : null}
                                {supportsOutboundFormat ? (
                                    <Field>
                                        <FieldLabel htmlFor="group-outbound-format">
                                            {t('form.outboundFormat.label')}
                                            <Hint text={t('form.outboundFormat.hint')} />
                                        </FieldLabel>
                                        <select
                                            id="group-outbound-format"
                                            value={outboundFormat}
                                            onChange={(e) => setOutboundFormat(normalizeOutboundFormat(e.target.value))}
                                            className="h-10 w-full rounded-lg border border-border/40 bg-card px-3 text-sm shadow-sm transition-[border-color,box-shadow,background-color] duration-300 outline-none hover:border-primary/15 focus-visible:border-ring focus-visible:ring-4 focus-visible:ring-ring/20 md:h-11"
                                        >
                                            {OUTBOUND_FORMAT_OPTIONS.map((option) => (
                                                <option key={option.value || 'auto'} value={option.value}>
                                                    {t(option.labelKey)}
                                                </option>
                                            ))}
                                        </select>
                                        <p className="mt-1 text-xs leading-5 text-muted-foreground">
                                            {t('form.outboundFormat.channelOverrideNotice')}
                                        </p>
                                    </Field>
                                ) : null}
                                {endpointType === 'video_generation' ? (
                                    <Field>
                                        <FieldLabel htmlFor="group-endpoint-provider">
                                            {t('form.endpointProvider.videoLabel')}
                                            <Hint text={t('form.endpointProvider.videoHint')} />
                                        </FieldLabel>
                                        <select
                                            id="group-endpoint-provider"
                                            value={endpointProvider}
                                            onChange={(e) => setEndpointProvider(normalizeEndpointProvider(e.target.value))}
                                            className="h-10 w-full rounded-lg border border-border/40 bg-card px-3 text-sm shadow-sm transition-[border-color,box-shadow,background-color] duration-300 outline-none hover:border-primary/15 focus-visible:border-ring focus-visible:ring-4 focus-visible:ring-ring/20 md:h-11"
                                        >
                                            {VIDEO_ENDPOINT_PROVIDER_OPTIONS.map((option) => (
                                                <option key={option.value || 'auto'} value={option.value}>
                                                    {option.label}
                                                </option>
                                            ))}
                                        </select>
                                    </Field>
                                ) : null}
                                {endpointType === 'image_generation' ? (
                                    <Field>
                                        <FieldLabel htmlFor="group-endpoint-provider">
                                            {t('form.endpointProvider.imageLabel')}
                                            <Hint text={t('form.endpointProvider.imageHint')} />
                                        </FieldLabel>
                                        <select
                                            id="group-endpoint-provider"
                                            value={endpointProvider}
                                            onChange={(e) => setEndpointProvider(normalizeEndpointProvider(e.target.value))}
                                            className="h-10 w-full rounded-lg border border-border/40 bg-card px-3 text-sm shadow-sm transition-[border-color,box-shadow,background-color] duration-300 outline-none hover:border-primary/15 focus-visible:border-ring focus-visible:ring-4 focus-visible:ring-ring/20 md:h-11"
                                        >
                                            {IMAGE_ENDPOINT_PROVIDER_OPTIONS.map((option) => (
                                                <option key={option.value || 'auto'} value={option.value}>
                                                    {option.label}
                                                </option>
                                            ))}
                                        </select>
                                    </Field>
                                ) : null}
                                {endpointType === 'audio_speech' ? (
                                    <Field>
                                        <FieldLabel htmlFor="group-endpoint-provider">
                                            {t('form.endpointProvider.audioSpeechLabel')}
                                            <Hint text={t('form.endpointProvider.audioSpeechHint')} />
                                        </FieldLabel>
                                        <select
                                            id="group-endpoint-provider"
                                            value={endpointProvider}
                                            onChange={(e) => setEndpointProvider(normalizeEndpointProvider(e.target.value))}
                                            className="h-10 w-full rounded-lg border border-border/40 bg-card px-3 text-sm shadow-sm transition-[border-color,box-shadow,background-color] duration-300 outline-none hover:border-primary/15 focus-visible:border-ring focus-visible:ring-4 focus-visible:ring-ring/20 md:h-11"
                                        >
                                            {AUDIO_SPEECH_ENDPOINT_PROVIDER_OPTIONS.map((option) => (
                                                <option key={option.value || 'auto'} value={option.value}>
                                                    {option.label}
                                                </option>
                                            ))}
                                        </select>
                                    </Field>
                                ) : null}
                            </div>

                            {!fieldCapabilities.known && <p role="status" className="text-sm text-muted-foreground">{t('form.categoryFields.unknownNotice')}</p>}
                            {embeddingProtocolConflict && (
                                <div role="alert" className="min-w-0 space-y-2 rounded-lg border border-amber-500/40 p-3 text-sm">
                                    <p>{t('form.categoryFields.embeddingConflict')}</p>
                                    <p className="break-words font-mono text-xs">{forwardMode} / {outboundFormat || 'auto'}</p>
                                    <Button type="button" variant="secondary" className="h-auto whitespace-normal" onClick={() => {
                                        setForwardMode('convert');
                                        setOutboundFormat('');
                                    }}>{t('form.categoryFields.resetEmbeddingProtocol')}</Button>
                                </div>
                            )}

                            {/* ── 高级配置（低频字段折叠） ── */}
                            <Accordion type="single" collapsible className="w-full">
                                <AccordionItem value="advanced" className="border-none">
                                    <AccordionTrigger className="py-2 text-xs text-muted-foreground hover:text-foreground hover:no-underline">
                                        <span className="inline-flex items-center gap-1.5">
                                            <SlidersHorizontal className="size-3.5" />
                                            {t('form.advancedSettings')}
                                        </span>
                                    </AccordionTrigger>
                                    <AccordionContent className="pb-0">
                                        <div className="grid grid-cols-1 gap-3 md:grid-cols-2 md:gap-4">
                                <Field className="col-span-full">
                                    <FieldLabel htmlFor="group-match-regex">{t('form.matchRegex')}</FieldLabel>
                                    <Input
                                        id="group-match-regex"
                                        value={matchRegex}
                                        onChange={(e) => setMatchRegex(e.target.value)}
                                        className="h-10 rounded-lg text-sm md:h-11"
                                        placeholder={t('form.matchRegexPlaceholder')}
                                    />
                                    {regexError && (
                                        <p className="mt-1 text-xs text-destructive">
                                            {t('form.matchRegexInvalid')}: {regexError}
                                        </p>
                                    )}
                                </Field>
                                <Field>
                                    <FieldLabel htmlFor="group-first-token-time-out">
                                        {t(fieldCapabilities.embedding ? 'form.categoryFields.embeddingHeaderTimeout' : 'form.firstTokenTimeOut')}
                                        <Hint text={t(fieldCapabilities.embedding ? 'form.categoryFields.embeddingHeaderTimeoutHint' : 'form.firstTokenTimeOutHint')} />
                                    </FieldLabel>
                                    <Input
                                        id="group-first-token-time-out"
                                        disabled={!fieldCapabilities.llmPath}
                                        type="number"
                                        inputMode="numeric"
                                        min={0}
                                        max={2147483647}
                                        step={1}
                                        value={String(firstTokenTimeOut)}
                                        onChange={(e) => {
                                            const raw = e.target.value;
                                            if (raw.trim() === '') {
                                                setFirstTokenTimeOut(0);
                                                return;
                                            }
                                            const n = Number.parseInt(raw, 10);
                                            setFirstTokenTimeOut(Number.isFinite(n) && n > 0 ? n : 0);
                                        }}
                                        className="h-10 rounded-lg text-sm md:h-11"
                                    />
                                </Field>
                                <Field>
                                    <FieldLabel htmlFor="group-attempt-time-out">
                                        {t('form.attemptTimeOut')}
                                        <Hint text={t('form.attemptTimeOutHint')} />
                                    </FieldLabel>
                                    <Input
                                        id="group-attempt-time-out"
                                        disabled={!fieldCapabilities.llmPath}
                                        type="number"
                                        inputMode="numeric"
                                        min={0}
                                        step={1}
                                        value={String(attemptTimeOut)}
                                        onChange={(e) => {
                                            const raw = e.target.value;
                                            if (raw.trim() === '') {
                                                setAttemptTimeOut(0);
                                                return;
                                            }
                                            const n = Number.parseInt(raw, 10);
                                            setAttemptTimeOut(Number.isFinite(n) && n > 0 ? n : 0);
                                        }}
                                        className="h-10 rounded-lg text-sm md:h-11"
                                    />
                                </Field>
                                {fieldCapabilities.chat && (
                                    <Field>
                                        <FieldLabel htmlFor="group-stream-idle-timeout">
                                            {t('form.streamIdleTimeout')}
                                            <TooltipProvider>
                                                <Tooltip>
                                                    <TooltipTrigger asChild>
                                                        <HelpCircle className="size-4 cursor-help text-muted-foreground" />
                                                    </TooltipTrigger>
                                                    <TooltipContent>
                                                        {t('form.streamIdleTimeoutHint')}
                                                    </TooltipContent>
                                                </Tooltip>
                                            </TooltipProvider>
                                        </FieldLabel>
                                        <Input
                                            id="group-stream-idle-timeout"
                                            type="number"
                                            inputMode="numeric"
                                            min={0}
                                            step={1}
                                            value={String(streamIdleTimeout)}
                                            onChange={(event) => {
                                                const rawValue = event.target.value;
                                                if (rawValue.trim() === '') {
                                                    setStreamIdleTimeout(0);
                                                    return;
                                                }
                                                const timeoutSeconds = Number.parseInt(rawValue, 10);
                                                setStreamIdleTimeout(Number.isFinite(timeoutSeconds) && timeoutSeconds > 0 ? timeoutSeconds : 0);
                                            }}
                                            className="h-10 rounded-lg text-sm md:h-11"
                                        />
                                    </Field>
                                )}
                                <Field>
                                    <FieldLabel htmlFor="group-request-timeout">{t('form.requestTimeout.label')}<Hint text={t('form.requestTimeout.hint')} /></FieldLabel>
                                    <Input id="group-request-timeout" type="number" min={0} max={86400} step={1} value={requestTimeout}
                                        onChange={(event) => setRequestTimeout(Math.min(86400, Math.max(0, Number.parseInt(event.target.value, 10) || 0)))} />
                                </Field>
                                <Field>
                                    <FieldLabel htmlFor="group-first-visible-recovery-timeout">
                                        {t('form.firstVisibleRecoveryTimeout.label')}
                                        <Hint text={t('form.firstVisibleRecoveryTimeout.hint')} />
                                    </FieldLabel>
                                    <Input
                                        id="group-first-visible-recovery-timeout"
                                        type="number"
                                        inputMode="numeric"
                                        min={0}
                                        max={86400}
                                        step={1}
                                        value={firstVisibleRecoveryTimeout ?? ''}
                                        placeholder={t('form.firstVisibleRecoveryTimeout.placeholder')}
                                        onChange={(event) => {
                                            const value = event.target.value;
                                            if (value.trim() === '') {
                                                setFirstVisibleRecoveryTimeout(null);
                                                return;
                                            }
                                            setFirstVisibleRecoveryTimeout(Number(value));
                                        }}
                                        className="h-10 rounded-lg text-sm md:h-11"
                                    />
                                </Field>
                                <Field>
                                    <FieldLabel htmlFor="group-relay-retry-count">{t('form.relayRetryCount.label')}<Hint text={t('form.relayRetryCount.hint')} /></FieldLabel>
                                    <Input id="group-relay-retry-count" type="number" min={-1} step={1} value={relayRetryCount}
                                        onChange={(event) => {
                                            const raw = event.target.value;
                                            const parsed = raw.trim() === '' ? -1 : Number.parseInt(raw, 10);
                                            setRelayRetryCount(Number.isFinite(parsed) ? Math.max(-1, parsed) : -1);
                                        }} />
                                </Field>
                                <Field>
                                    <FieldLabel htmlFor="group-relay-route-retries">{t('form.relayRouteRetries.label')}<Hint text={t('form.relayRouteRetries.hint')} /></FieldLabel>
                                    <Input id="group-relay-route-retries" type="number" min={-1} step={1} value={relayRouteRetries}
                                        onChange={(event) => {
                                            const raw = event.target.value;
                                            const parsed = raw.trim() === '' ? -1 : Number.parseInt(raw, 10);
                                            setRelayRouteRetries(Number.isFinite(parsed) ? Math.max(-1, parsed) : -1);
                                        }} />
                                </Field>
                                {fieldCapabilities.chat && (
                                    <Field>
                                        <FieldLabel htmlFor="group-forward-mode">{t('form.forwardMode.label')}<Hint text={t('form.forwardMode.hint')} /></FieldLabel>
                                        <select id="group-forward-mode" value={forwardMode} onChange={(event) => setForwardMode(event.target.value as GroupEditorValues['forward_mode'])}
                                            className="h-10 w-full min-w-0 rounded-lg border border-border/40 bg-card px-3 text-sm">
                                            {(['inherit', 'convert', 'passthrough', 'raw'] as const).map((value) => <option key={value} value={value}>{t(`form.forwardMode.${value}`)}</option>)}
                                        </select>
                                    </Field>
                                )}
                                {fieldCapabilities.chat && (
                                    <Field className="col-span-full">
                                        <FieldLabel htmlFor="group-stream-keepalive">{t('form.streamKeepalive.label')}<Hint text={t('form.streamKeepalive.hint')} /></FieldLabel>
                                        <Switch id="group-stream-keepalive" checked={streamKeepalive} onCheckedChange={setStreamKeepalive} />
                                    </Field>
                                )}
                                {fieldCapabilities.chat && (
                                    <Field className="col-span-full">
                                        <FieldLabel htmlFor="group-assistant-prefill">{t('form.assistantPrefill.label')}<Hint text={t('form.assistantPrefill.hint')} /></FieldLabel>
                                        <Switch id="group-assistant-prefill" checked={assistantPrefill} onCheckedChange={setAssistantPrefill} />
                                    </Field>
                                )}
                                <p className="col-span-full text-xs leading-5 text-muted-foreground">
                                    {t(fieldCapabilities.chat ? 'form.channelOverrideNotice' : fieldCapabilities.embedding ? 'form.categoryFields.embeddingNotice' : 'form.categoryFields.mediaNotice')}
                                </p>
                                <Field>
                                    <FieldLabel htmlFor="group-session-keep-time">
                                        {t('form.sessionKeepTime')}
                                        <Hint text={t('form.sessionKeepTimeHint')} />
                                    </FieldLabel>
                                    <Input
                                        id="group-session-keep-time"
                                        type="number"
                                        inputMode="numeric"
                                        min={0}
                                        step={1}
                                        value={String(sessionKeepTime)}
                                        onChange={(event) => {
                                            const rawValue = event.target.value;
                                            if (rawValue.trim() === '') {
                                                setSessionKeepTime(0);
                                                return;
                                            }
                                            const durationSeconds = Number.parseInt(rawValue, 10);
                                            setSessionKeepTime(Number.isFinite(durationSeconds) && durationSeconds > 0 ? durationSeconds : 0);
                                        }}
                                        className="h-10 rounded-lg text-sm md:h-11"
                                    />
                                </Field>
                                {fieldCapabilities.chat && (
                                    <Field className="col-span-full">
                                        <FieldLabel htmlFor="group-hedge-enabled">
                                            {t('form.hedgeEnabled')}
                                            <Hint text={t('form.hedgeEnabledHint')} />
                                        </FieldLabel>
                                        <div className="flex min-h-10 items-center gap-3 rounded-lg border border-border/40 bg-card px-3 py-2 md:min-h-11">
                                            <Switch
                                                id="group-hedge-enabled"
                                                checked={hedgeEnabled}
                                                onCheckedChange={setHedgeEnabled}
                                            />
                                            <span className="text-sm text-muted-foreground">{t('form.hedgeEnabled')}</span>
                                        </div>
                                        <p className="mt-1 text-xs leading-5 text-muted-foreground">{t('form.hedgeEnabledHint')}</p>
                                    </Field>
                                )}
                                {fieldCapabilities.chat && (
                                    <Field>
                                        <FieldLabel htmlFor="group-hedge-delay-ms">
                                            {t('form.hedgeDelayMs')}
                                            <Hint text={t('form.hedgeDelayMsHint')} />
                                        </FieldLabel>
                                        <Input
                                            id="group-hedge-delay-ms"
                                            type="number"
                                            inputMode="numeric"
                                            min={0}
                                            max={30000}
                                            step={1}
                                            value={String(hedgeDelayMs)}
                                            aria-invalid={showValidation && !hedgeDelayValid ? true : undefined}
                                            onChange={(event) => {
                                                const raw = event.target.value;
                                                const parsed = raw.trim() === '' ? 0 : Number.parseInt(raw, 10);
                                                setHedgeDelayMs(Number.isFinite(parsed) ? parsed : 0);
                                            }}
                                            className={cn('h-10 rounded-lg text-sm md:h-11', showValidation && !hedgeDelayValid && 'border-destructive focus-visible:ring-destructive/20')}
                                        />
                                        {showValidation && !hedgeDelayValid ? <p className="mt-1 text-xs text-destructive">{t('form.hedgeDelayMsInvalid')}</p> : null}
                                    </Field>
                                )}
                                {fieldCapabilities.chat && (
                                    <Field>
                                        <FieldLabel htmlFor="group-reasoning-buffer-strategy">
                                            {t('form.reasoningBufferStrategy.label')}
                                            <Hint text={t('form.reasoningBufferStrategy.hint')} />
                                            <Hint text={t('form.reasoningBufferStrategy.groupHint')} />
                                        </FieldLabel>
                                        <select
                                            id="group-reasoning-buffer-strategy"
                                            value={reasoningBufferStrategy}
                                            onChange={(event) => setReasoningBufferStrategy(event.target.value)}
                                            className="h-10 w-full rounded-lg border border-border/40 bg-card px-3 text-sm shadow-sm transition-[border-color,box-shadow,background-color] duration-300 outline-none hover:border-primary/15 focus-visible:border-ring focus-visible:ring-4 focus-visible:ring-ring/20 md:h-11"
                                        >
                                            <option value="">{t('form.reasoningBufferStrategy.useGlobal')}</option>
                                            <option value="buffer">{t('form.reasoningBufferStrategy.buffer')}</option>
                                            <option value="immediate">{t('form.reasoningBufferStrategy.immediate')}</option>
                                        </select>
                                    </Field>
                                )}
                                {fieldCapabilities.chat && (
                                    <Field>
                                        <FieldLabel htmlFor="group-default-reasoning-effort">
                                            {t('form.defaultReasoningEffort.label')}
                                            <Hint text={t('form.defaultReasoningEffort.hint')} />
                                        </FieldLabel>
                                        <select
                                            id="group-default-reasoning-effort"
                                            value={defaultReasoningEffort}
                                            onChange={(event) => setDefaultReasoningEffort(event.target.value)}
                                            className="h-10 w-full rounded-lg border border-border/40 bg-card px-3 text-sm shadow-sm transition-[border-color,box-shadow,background-color] duration-300 outline-none hover:border-primary/15 focus-visible:border-ring focus-visible:ring-4 focus-visible:ring-ring/20 md:h-11"
                                        >
                                            <option value="">{t('form.defaultReasoningEffort.off')}</option>
                                            <option value="auto">{t('form.defaultReasoningEffort.auto')}</option>
                                            <option value="minimal">{t('form.defaultReasoningEffort.minimal')}</option>
                                            <option value="low">{t('form.defaultReasoningEffort.low')}</option>
                                            <option value="medium">{t('form.defaultReasoningEffort.medium')}</option>
                                            <option value="high">{t('form.defaultReasoningEffort.high')}</option>
                                            <option value="xhigh">{t('form.defaultReasoningEffort.xhigh')}</option>
                                            <option value="max">{t('form.defaultReasoningEffort.max')}</option>
                                        </select>
                                    </Field>
                                )}
                                {fieldCapabilities.chat && (
                                    <Field className="col-span-full">
                                        <span className="inline-flex items-center gap-2 text-sm font-medium leading-none">
                                            {t('form.reasoningForceOverride.label')}
                                            <Hint text={t('form.reasoningForceOverride.hint')} />
                                        </span>
                                        <label
                                            htmlFor="group-reasoning-force-override"
                                            className="flex min-w-0 items-center gap-2 rounded-lg border border-border/20 bg-card px-3 py-2 text-sm text-card-foreground"
                                        >
                                            <Switch
                                                id="group-reasoning-force-override"
                                                checked={reasoningForceOverride}
                                                onCheckedChange={setReasoningForceOverride}
                                            />
                                            <span className="min-w-0">{t('form.reasoningForceOverride.enable')}</span>
                                        </label>
                                    </Field>
                                )}
                                {fieldCapabilities.chat && (
                                    <Field className="col-span-full">
                                        <FieldLabel htmlFor="group-param-override">
                                            {t('form.paramOverride.label')}
                                            <Hint text={t('form.paramOverride.hint')} />
                                        </FieldLabel>
                                        <textarea
                                            id="group-param-override"
                                            value={paramOverride}
                                            onChange={(event) => setParamOverride(event.target.value)}
                                            rows={3}
                                            placeholder={t.raw('form.paramOverride.placeholder')}
                                            className="min-w-0 w-full max-w-full resize-y rounded-lg border border-border/40 bg-card px-3 py-2 font-mono text-xs shadow-sm transition-[border-color,box-shadow] duration-300 outline-none hover:border-primary/15 focus-visible:border-ring focus-visible:ring-4 focus-visible:ring-ring/20 md:text-sm"
                                        />
                                    </Field>
                                )}
                                <Field className="col-span-full" aria-labelledby="group-custom-headers-label">
                                    <div className="flex min-w-0 flex-wrap items-center justify-between gap-2">
                                        <span id="group-custom-headers-label" className="inline-flex items-center gap-2 text-sm font-medium">
                                            {t('form.customHeader.label')}
                                            <Hint text={t('form.customHeader.hint')} />
                                        </span>
                                        <button
                                            disabled={!fieldCapabilities.known}
                                            type="button"
                                            onClick={() => setCustomHeaders([...customHeaders, { header_key: '', header_value: '' }])}
                                            className="inline-flex shrink-0 items-center gap-1 rounded-md px-2 py-1 text-xs font-medium text-primary transition-colors hover:bg-primary/8"
                                        >
                                            <Plus className="size-3.5" aria-hidden="true" />
                                            {t('form.customHeader.add')}
                                        </button>
                                    </div>
                                    {customHeaders.length === 0 ? (
                                        <p className="text-xs text-muted-foreground">{t('form.customHeader.empty')}</p>
                                    ) : (
                                        <div className="min-w-0 space-y-2">
                                            {customHeaders.map((header, index) => (
                                                <div key={index} className="grid min-w-0 grid-cols-[minmax(0,1fr)_auto] items-center gap-2 @[28rem]/group-settings:grid-cols-[minmax(0,1fr)_minmax(0,1.6fr)_auto]">
                                                    <Input
                                                        disabled={!fieldCapabilities.known}
                                                        value={header.header_key}
                                                        onChange={(event) => {
                                                            const nextHeaders = [...customHeaders];
                                                            nextHeaders[index] = { ...header, header_key: event.target.value };
                                                            setCustomHeaders(nextHeaders);
                                                        }}
                                                        placeholder={t('form.customHeader.keyPlaceholder')}
                                                        className="h-9 min-w-0 rounded-lg text-sm"
                                                        aria-label={t('form.customHeader.keyPlaceholder')}
                                                    />
                                                    <Input
                                                        disabled={!fieldCapabilities.known}
                                                        value={header.header_value}
                                                        onChange={(event) => {
                                                            const nextHeaders = [...customHeaders];
                                                            nextHeaders[index] = { ...header, header_value: event.target.value };
                                                            setCustomHeaders(nextHeaders);
                                                        }}
                                                        placeholder={t('form.customHeader.valuePlaceholder')}
                                                        className="col-start-1 row-start-2 h-9 min-w-0 rounded-lg text-sm @[28rem]/group-settings:col-start-2 @[28rem]/group-settings:row-start-1"
                                                        aria-label={t('form.customHeader.valuePlaceholder')}
                                                    />
                                                    <button
                                                        disabled={!fieldCapabilities.known}
                                                        type="button"
                                                        onClick={() => setCustomHeaders(customHeaders.filter((_, headerIndex) => headerIndex !== index))}
                                                        className="col-start-2 row-start-1 rounded-md p-2 text-muted-foreground transition-colors hover:bg-destructive/8 hover:text-destructive @[28rem]/group-settings:col-start-3"
                                                        aria-label={t('form.customHeader.remove')}
                                                    >
                                                        <Trash2 className="size-4" aria-hidden="true" />
                                                    </button>
                                                </div>
                                            ))}
                                        </div>
                                    )}
                                </Field>
                                <Field className="col-span-full">
                                    <FieldLabel htmlFor="group-condition">
                                        {t('form.condition.label')}
                                        <Hint text={`${t('form.condition.hint')}\n${conditionPlaceholder}`} />
                                    </FieldLabel>
                                    <Input
                                        id="group-condition"
                                        value={condition}
                                        onChange={(e) => setCondition(e.target.value)}
                                        className="h-10 rounded-lg font-mono text-xs md:h-11"
                                        placeholder={conditionPlaceholder}
                                    />
                                </Field>
                                        </div>
                                    </AccordionContent>
                                </AccordionItem>
                            </Accordion>

                            <div className="space-y-2">
                                <div className="inline-flex items-center gap-1.5 rounded-md border border-border/25 bg-card px-2 py-0.5 text-[0.64rem] font-semibold text-muted-foreground md:gap-2 md:rounded-full md:px-3 md:py-1 md:text-[0.68rem]">
                                    <Sparkles className="size-3 md:size-3.5" />
                                    {t('mode.auto')}
                                </div>
                                <div className="grid grid-cols-2 gap-1.5 sm:grid-cols-3 md:grid-cols-5 md:gap-2">
                                    {([1, 2, 3, 4, 5] as const).map((m) => (
                                        <button
                                            key={m}
                                            type="button"
                                            onClick={() => setMode(m)}
                                            className={cn(
                                                'rounded-lg px-2 py-1.5 text-[10px] font-medium transition-[transform,border-color,background-color,box-shadow] duration-300 md:px-3 md:py-2 md:text-xs',
                                                    mode === m
                                                    ? 'border border-primary/20 bg-primary text-primary-foreground'
                                                    : 'border border-border/30 bg-card text-foreground hover:-translate-y-0.5 hover:border-primary/16 hover:bg-card'
                                            )}
                                        >
                                            {t(`mode.${MODE_LABELS[m]}`)}
                                        </button>
                                    ))}
                                </div>
                            </div>
                        </section>

                        <section className="flex min-h-[34rem] min-w-0 flex-col gap-3 rounded-xl border border-border/30 bg-card p-3 md:gap-4 md:p-5 2xl:min-h-0">
                            <div className="flex flex-wrap items-center justify-between gap-3">
                                <div className="space-y-1.5 md:space-y-2">
                                    <div className="inline-flex items-center gap-1.5 rounded-md border border-primary/12 bg-card px-2 py-0.5 text-[0.64rem] font-semibold text-primary md:gap-2 md:rounded-full md:px-3 md:py-1 md:text-[0.68rem]">
                                        <FlaskConical className="size-3 md:size-3.5" />
                                        {t('form.items')}
                                    </div>
                                    <p className="text-xs text-muted-foreground md:text-sm">{t('card.empty')}</p>
                                </div>
                                <div className="inline-flex items-center gap-2 rounded-full border border-border/25 bg-card px-3 py-1 text-xs text-muted-foreground">
                                    {selectedMembers.length}
                                </div>
                            </div>
                            {showValidation && selectedMembers.length === 0 && (
                                <p className="text-xs text-destructive">{t('form.membersRequired')}</p>
                            )}

                            <div className="grid min-w-0 grid-cols-1 gap-3 2xl:min-h-0 2xl:flex-1 2xl:[contain:size] 2xl:grid-cols-[minmax(18rem,0.92fr)_minmax(20rem,1.18fr)] 2xl:gap-4">
                                <ModelPickerSection
                                    modelChannels={enabledModelChannels}
                                    selectedMembers={selectedMembers}
                                    onAdd={handleAddMember}
                                    onAutoAdd={handleAutoAdd}
                                    autoAddDisabled={autoAddDisabled}
                                />
                                <SortSection
                                    members={selectedMembers}
                                    onReorder={setSelectedMembers}
                                    onRemove={handleRemoveMember}
                                    onWeightChange={handleWeightChange}
                                    onRetryOverrideChange={handleRetryOverrideChange}
                                    removingIds={removingIds}
                                    showWeight={mode === 4 || mode === 5}
                                    showRetryOverride
                                    onClear={handleClearMembers}
                                />
                            </div>
                        </section>
                    </div>
                </FieldGroup>
            </div>

            <div className="shrink-0 pr-1 pt-4 pb-[calc(env(safe-area-inset-bottom)+0.5rem)]">
                <div className="flex gap-2">
                    {onCancel && (
                        <Button type="button" variant="secondary" className="h-11 flex-1 rounded-lg" onClick={onCancel}>
                            {t('detail.actions.cancel')}
                        </Button>
                    )}
                    <Button
                        type="submit"
                        disabled={!isValid || isSubmitting}
                        className="h-11 flex-1 rounded-lg"
                    >
                        {isSubmitting ? submittingText : submitText}
                    </Button>
                </div>
            </div>
        </form>
    );
}
