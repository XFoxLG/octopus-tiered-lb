import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import { createRequire } from 'node:module';
import ts from 'typescript';
import { renderToStaticMarkup } from 'react-dom/server';
import { createTranslator } from 'next-intl';

const require = createRequire(import.meta.url);
const read = (path) => fs.readFileSync(new URL(path, import.meta.url), 'utf8');
let sequence = 0;
function load(path, dependencies = {}) {
    const evaluatedModule = { exports: {} };
    const code = ts.transpileModule(read(path), { compilerOptions: { module: ts.ModuleKind.CommonJS, target: ts.ScriptTarget.ES2022, jsx: ts.JsxEmit.ReactJSX } }).outputText;
    vm.runInNewContext(code, { module: evaluatedModule, exports: evaluatedModule.exports, URL, crypto: { randomUUID: () => `endpoint-${++sequence}` }, require: (id) => dependencies[id] ?? require(id) });
    return evaluatedModule.exports;
}
const helpers = load('../src/components/modules/channel/connection-config.ts');
function all(node, predicate) {
    if (Array.isArray(node)) return node.flatMap((child) => all(child, predicate));
    if (!node?.props) return [];
    return [...(predicate(node) ? [node] : []), ...all(node.props.children, predicate)];
}
function fixture({ locale = 'en', value = helpers.newConnectionConfig(), preview, previewError = false, previewLoading = false, legacyMode = false } = {}) {
    let config = legacyMode ? undefined : value;
    let refIndex = 0;
    const refs = [];
    const messages = JSON.parse(read(`../public/locale/${locale}.json`));
    const translate = createTranslator({ locale: locale.replace('_', '-'), messages, namespace: 'channel.connection', onError: (error) => { throw error; } });
    const { ConnectionEditor } = load('../src/components/modules/channel/ConnectionEditor.tsx', {
        react: {
            useState: (initial) => [initial, () => {}],
            // 直接调用组件函数时没有真正的 commit 阶段：同步执行 effect，模拟首帧后的预填回写。
            useEffect: (effect) => { effect(); },
            useRef: (initial) => refs[refIndex++] ?? (refs[refIndex - 1] = { current: initial }),
        },
        'next-intl': { useTranslations: () => translate },
        '@/api/endpoints/channel': { useChannelConnectionPreview: () => ({ data: preview, isError: previewError, isLoading: previewLoading, refetch: () => {} }) },
        '@/components/ui/button': { Button: 'button' },
        '@/components/ui/input': { Input: 'input' },
        './connection-config': helpers,
    });
    const render = () => { refIndex = 0; return ConnectionEditor({ value: config, onChange: (next) => { config = next; }, channelId: legacyMode ? 9 : undefined, idPrefix: 'fixture' }); };
    return { render, get value() { return config; } };
}
test('new interfaces share URLs without sharing identity; reordering and deletion preserve catalog ownership', () => {
    const ui = fixture();
    const first = ui.value.endpoints[0].id;
    all(ui.render(), (e) => e.type === 'button' && e.props.children?.[1] === 'Add interface')[0].props.onClick();
    const second = ui.value.endpoints[1].id;
    assert.notEqual(first, second);
    all(ui.render(), (e) => e.type === 'input' && e.props.type === 'url').slice(0, 2).forEach((entry) => entry.props.onChange({ target: { value: 'https://example.com/v1' } }));
    all(ui.render(), (e) => e.props['aria-label'] === 'Move interface 2 up')[0].props.onClick();
    assert.equal(ui.value.endpoints[0].id, second);
    assert.equal(ui.value.catalog.endpoint_id, first);
    all(ui.render(), (e) => e.props['aria-label'] === 'Remove interface 2')[0].props.onClick();
    assert.equal(ui.value.catalog.format, 'manual');
    assert.equal(ui.value.endpoints.length, 1);
});
test('legacy configuration is prefilled automatically as the draft without a confirmation step', () => {
    const proposed = helpers.newConnectionConfig();
    const ui = fixture({ legacyMode: true, preview: { automatic: true, config: proposed, groups: [] } });
    const markup = renderToStaticMarkup(ui.render());
    assert.equal(ui.value, proposed);
    assert.match(markup, /Interfaces and addresses/);
    assert.doesNotMatch(markup, /confirm migration/i);
});
test('non-equivalent legacy preview is still applied silently as the draft', () => {
    const proposed = helpers.newConnectionConfig();
    const ui = fixture({ legacyMode: true, preview: { automatic: false, config: proposed, reason: 'groups' } });
    ui.render();
    assert.equal(ui.value, proposed);
});
test('a failed preview never sticks on loading and offers manual configuration', () => {
    const ui = fixture({ legacyMode: true, preview: { automatic: false, reason: 'multiple_or_missing_addresses' }, previewLoading: false });
    const buttons = all(ui.render(), (node) => node.type === 'button');
    assert.ok(buttons.some((button) => button.props.children === 'Configure manually'));
    assert.doesNotMatch(renderToStaticMarkup(buttons[0]), /Loading legacy configuration/);
});
test('preview request errors provide the same manual escape hatch', () => {
    const ui = fixture({ legacyMode: true, previewError: true });
    const manual = all(ui.render(), (node) => node.type === 'button' && node.props.children === 'Configure manually')[0];
    manual.props.onClick();
    assert.equal(ui.value.selection, 'same_protocol');
    assert.equal(ui.value.endpoints.length, 1);
});
test('catalog format follows a source change only when it had followed the old protocol', () => {
    assert.equal(helpers.catalogFormatForEndpointProtocol('messages'), 'anthropic');
    assert.equal(helpers.autoCatalogFormatOnEndpointChange('chat', 'messages', 'openai'), 'anthropic');
    assert.equal(helpers.autoCatalogFormatOnEndpointChange('chat', 'responses', 'anthropic'), 'anthropic');
    assert.equal(helpers.autoCatalogFormatOnEndpointChange('messages', 'gemini', 'anthropic'), 'gemini');
});
test('brand choices are retired while Chat retains an optional MiMo profile', () => {
    const ui = fixture();
    const options = all(ui.render(), (e) => e.type === 'option').map((e) => e.props.value);
    assert.ok(options.includes('mimo'));
    assert.ok(!options.includes('cloudflare'));
    assert.ok(!options.includes('volcengine'));
});
for (const locale of ['en', 'zh_hans', 'zh_hant']) test(`${locale}: interface fields render real labels and keyboard controls`, () => {
    const ui = fixture({ locale });
    const markup = renderToStaticMarkup(ui.render());
    assert.doesNotMatch(markup, /channel\.connection\./);
    assert.match(markup, /aria-live="polite"/);
    assert.match(markup, /<label[^>]*for="fixture-endpoint-/);
    assert.match(markup, /<summary/);
    assert.ok(all(ui.render(), (e) => e.type === 'button').every((e) => e.props.type === 'button'));
});

test('native disclosure arrows match the app chevron and stay keyboard visible', () => {
    for (const path of ['ConnectionEditor.tsx', 'Form.tsx']) {
        const source = read(`../src/components/modules/channel/${path}`);
        assert.match(source, /\[&::-webkit-details-marker\]:hidden/);
        assert.match(source, /group-open:rotate-180/);
        assert.match(source, /focus-visible:ring-2 focus-visible:ring-ring/);
    }
});
test('URL previews preserve custom prefixes and do not show query credentials', () => {
  const endpoint = { ...helpers.newEndpoint(), url: 'https://example.com/proxy%2Ftenant?token=secret&x=1' };
  const preview = helpers.connectionURLPreview(endpoint);
  assert.match(preview, /proxy%2Ftenant\/chat\/completions/);
  assert.doesNotMatch(preview, /secret/);
  endpoint.url_mode = 'full'; endpoint.url = 'https://example.com/custom%2Fpath?z=2&a=1';
  assert.equal(helpers.connectionURLPreview(endpoint), endpoint.url);
  assert.equal(helpers.canFetchConnectionModels({ ...helpers.newConnectionConfig(), catalog: { format: 'manual' } }), false);
});

test('Tasks selection preserves the draft and restores its address after direct mode', () => {
    const value = helpers.newConnectionConfig();
    value.endpoints[0] = { ...value.endpoints[0], url: 'https://example.com/v1', headers: [{header_key: 'X-Fixture', header_value: 'preserved'}] };
    const ui = fixture({ value });
    const transport = () => all(ui.render(), (node) => node.type === 'select' && node.props.id?.endsWith('-transport'))[0];
    transport().props.onChange({ target: { value: 'catie_tasks' } });
    assert.equal(ui.value.version, 2);
    assert.equal(ui.value.endpoints[0].auth, 'default');
    assert.equal(ui.value.endpoints[0].forward_mode, undefined);
    const taskInput = all(ui.render(), (node) => node.type === 'input' && node.props.id?.endsWith('-task-url'))[0];
    taskInput.props.onChange({ target: { value: 'https://example.com/v1/openai/tasks' } });
    transport().props.onChange({ target: { value: 'direct' } });
    assert.equal(ui.value.version, 1);
    assert.equal(ui.value.endpoints[0].task_api_url, undefined);
    transport().props.onChange({ target: { value: 'catie_tasks' } });
    assert.equal(ui.value.endpoints[0].task_api_url, 'https://example.com/v1/openai/tasks');
    assert.equal(ui.value.endpoints[0].url, value.endpoints[0].url);
    assert.deepEqual(ui.value.endpoints[0].headers, value.endpoints[0].headers);
});

test('incompatible Tasks choices are disabled rather than rewriting authentication or forwarding', () => {
    for (const overrides of [{auth:'api_key'}, {forward_mode:'raw'}, {compatibility:'mimo'}]) {
        const value = helpers.newConnectionConfig();
        value.endpoints[0] = { ...value.endpoints[0], ...overrides };
        const ui = fixture({value});
        const option = all(ui.render(), (node) => node.type === 'option' && node.props.value === 'catie_tasks')[0];
        assert.equal(option.props.disabled, true);
        assert.match(renderToStaticMarkup(ui.render()), /Select standard Chat conversion/);
        assert.deepEqual(ui.value.endpoints[0], value.endpoints[0]);
        const normalized = helpers.normalizeConnectionConfig({...value, version:2});
        assert.deepEqual(normalized.endpoints, value.endpoints);
        assert.equal(normalized.version,1);
    }
});

test('Tasks URL errors bind to the input and previews never expose credentials', () => {
    const value = helpers.newConnectionConfig();
    value.endpoints[0] = {...value.endpoints[0], url:'https://example.com/v1', transport:'catie_tasks', task_api_url:'https://other.example/v1/tasks'};
    const ui = fixture({value});
    const input = all(ui.render(), (node) => node.type === 'input' && node.props.id?.endsWith('-task-url'))[0];
    assert.equal(input.props['aria-invalid'],true);
    assert.equal(input.props['aria-describedby'],input.props.id+'-error');
    assert.match(renderToStaticMarkup(ui.render()), /same origin/);
    assert.equal(helpers.taskURLProblem({...value.endpoints[0],task_api_url:'https://example.com/tasks?'}), 'query');
    assert.equal(helpers.taskURLProblem({...value.endpoints[0],task_api_url:'https://example.com:443/tasks'}), undefined);
    const unsafe = {...value.endpoints[0],task_api_url:'https://user:private@example.com/tasks?token=secret'};
    for (const preview of Object.values(helpers.taskTransportPreviews(unsafe))) {
        assert.doesNotMatch(preview,/private|secret|user/);
    }
});

test('rerank interfaces keep their root, preview /v1/rerank, and map to the OpenAI catalog', () => {
  const rerank = { ...helpers.newEndpoint(), protocol: 'rerank' };
  assert.equal(helpers.catalogFormatForEndpointProtocol('rerank'), 'openai');
  assert.equal(helpers.autoCatalogFormatOnEndpointChange('embeddings', 'rerank', 'openai'), 'openai');
  rerank.url = 'https://example.com/custom-root/v1';
  assert.equal(helpers.connectionURLPreview(rerank), 'https://example.com/custom-root/v1/rerank');
  rerank.url = 'https://example.com';
  assert.equal(helpers.connectionURLPreview(rerank), 'https://example.com/v1/rerank');
  rerank.url_mode = 'full';
  rerank.url = 'https://example.com/exact/rerank?token=secret';
  const preview = helpers.connectionURLPreview(rerank);
  assert.match(preview, /^https:\/\/example\.com\/exact\/rerank\?token=/);
  assert.doesNotMatch(preview, /secret/);
});

test('image interfaces are media-only, preview exact paths, and select task recovery explicitly', () => {
    const generation = { ...helpers.newEndpoint(), protocol: 'image_generation', url: 'https://image.example/proxy/v1' };
    const edit = { ...helpers.newEndpoint(), protocol: 'image_edit', url: 'https://image.example/v1' };
    assert.equal(helpers.connectionURLPreview(generation), 'https://image.example/proxy/v1/images/generations');
    assert.equal(helpers.connectionURLPreview(edit), 'https://image.example/v1/images/edits');
    assert.equal(helpers.canUseImageTaskTransport(generation, 'lupi_image_tasks'), true);
    assert.equal(helpers.canUseImageTaskTransport(edit, 'lupi_image_tasks'), false);
    assert.equal(helpers.canUseImageTaskTransport(edit, 'pipi_image_tasks'), true);
    generation.transport = 'lupi_image_tasks';
    const previews = helpers.imageTaskTransportPreviews(generation);
    assert.equal(previews.submit, 'https://image.example/proxy/v1/images/generations');
    assert.equal(previews.query, 'https://image.example/api/image-tasks?ids={task_id}');
    assert.equal(helpers.normalizeConnectionConfig({ version: 1, endpoints: [generation] }).version, 3);
});

test('Sub2API image tasks preserve each endpoint and show submission and query URLs', () => {
    for (const protocol of ['image_generation', 'image_edit']) {
        const endpoint = {
            ...helpers.newEndpoint(), protocol, url: 'https://image.example/proxy/v1', auth: 'bearer',
            headers: [{ header_key: 'X-Fixture', header_value: 'preserved' }],
        };
        const value = { version: 3, selection: 'configured', endpoints: [endpoint], catalog: { format: 'manual' } };
        const ui = fixture({ value });
        const transport = () => all(ui.render(), (node) => node.type === 'select' && node.props.id?.endsWith('-image-transport'))[0];
        const options = all(transport(), (node) => node.type === 'option');
        assert.equal(options.find((node) => node.props.value === 'sub2api_image_tasks').props.disabled, false);
        assert.ok(options.some((node) => node.props.value === 'direct'));
        assert.ok(options.some((node) => node.props.value === 'pipi_image_tasks'));

        transport().props.onChange({ target: { value: 'sub2api_image_tasks' } });
        assert.equal(transport().props.value, 'sub2api_image_tasks');
        assert.deepEqual(JSON.parse(JSON.stringify(ui.value.endpoints[0])), { ...endpoint, transport: 'sub2api_image_tasks' });
        assert.equal(ui.value.endpoints[0].task_api_url, undefined);
        const markup = renderToStaticMarkup(ui.render());
        const suffix = protocol === 'image_generation' ? 'generations' : 'edits';
        assert.ok(markup.includes(`https://image.example/proxy/v1/images/${suffix}/async`));
        assert.ok(markup.includes(`Example request URL: https://image.example/proxy/v1/images/${suffix}/async`));
        assert.ok(markup.includes('https://image.example/proxy/v1/images/tasks/{task_id}'));
        assert.doesNotMatch(markup, /Lupi asynchronous tasks support image generation only\./);
        assert.match(markup, /Sub2API has no single-task cancel endpoint\. Stopping polling may leave the task running upstream\./);
        assert.equal(all(ui.render(), (node) => node.type === 'input' && node.props.id?.endsWith('-task-url')).length, 0);
        assert.equal(all(ui.render(), (node) => node.type === 'dt' && node.props.children === 'Cancel').length, 0);
        const hintID = transport().props['aria-describedby'];
        assert.equal(all(ui.render(), (node) => node.props.id === hintID).length, 1);

        transport().props.onChange({ target: { value: 'direct' } });
        assert.equal(transport().props.value, 'direct');
        assert.deepEqual(JSON.parse(JSON.stringify(ui.value.endpoints[0])), endpoint);
        assert.doesNotMatch(renderToStaticMarkup(ui.render()), /no single-task cancel endpoint/);
    }
});

test('Sub2API image task previews preserve tenant queries and derive the edit operation', () => {
    const endpoint = {
        ...helpers.newEndpoint(), protocol: 'image_edit', transport: 'sub2api_image_tasks',
        url: 'https://image.example/proxy/v1?tenant=a',
    };
    assert.deepEqual(JSON.parse(JSON.stringify(helpers.imageTaskTransportPreviews(endpoint))), {
        submit: 'https://image.example/proxy/v1/images/edits/async?tenant=a',
        query: 'https://image.example/proxy/v1/images/tasks/{task_id}?tenant=a',
    });
});

test('Sub2API image task choices require standard image conversion with a base URL and Bearer credentials', () => {
    for (const overrides of [
        { auth: 'api_key' }, { auth: 'none' }, { forward_mode: 'raw' },
        { forward_mode: 'passthrough' }, { compatibility: 'legacy' }, { url_mode: 'full' },
    ]) {
        const endpoint = { ...helpers.newEndpoint(), protocol: 'image_generation', url: 'https://image.example/v1', ...overrides };
        const value = { version: 3, selection: 'configured', endpoints: [endpoint], catalog: { format: 'manual' } };
        const ui = fixture({ value });
        const option = all(ui.render(), (node) => node.type === 'option' && node.props.value === 'sub2api_image_tasks')[0];
        assert.equal(option.props.disabled, true);
        assert.deepEqual(JSON.parse(JSON.stringify(ui.value)), value);
    }
    const chatUI = fixture();
    assert.equal(all(chatUI.render(), (node) => node.type === 'option' && node.props.value === 'sub2api_image_tasks').length, 0);
});

for (const locale of ['en', 'zh_hans', 'zh_hant']) test(`${locale}: Sub2API image task labels and polling guidance render without missing keys`, () => {
    const endpoint = { ...helpers.newEndpoint(), protocol: 'image_edit', url: 'https://image.example/v1', transport: 'sub2api_image_tasks' };
    const value = { version: 3, selection: 'configured', endpoints: [endpoint], catalog: { format: 'manual' } };
    const ui = fixture({ locale, value });
    const messages = JSON.parse(read(`../public/locale/${locale}.json`)).channel.connection;
    const option = all(ui.render(), (node) => node.type === 'option' && node.props.value === 'sub2api_image_tasks')[0];
    assert.equal(option.props.children, messages.transportSub2apiTasks);
    assert.equal(option.props.disabled, false);
    const markup = renderToStaticMarkup(ui.render());
    assert.doesNotMatch(markup, /channel\.connection\./);
    assert.ok(markup.includes(messages.sub2apiTaskHint));
    assert.match(markup, /\/images\/tasks\/\{task_id\}/);
});

test('switching a catalog source to image generation keeps its OpenAI catalog and image URL', () => {
    const value = helpers.newConnectionConfig();
    value.endpoints[0].url = 'https://image.example';
    value.catalog.url = 'https://image.example/v1/models';
    const ui = fixture({ value });
    const protocol = () => all(ui.render(), (node) => node.type === 'select' && node.props.id?.endsWith('-protocol'))[0];
    protocol().props.onChange({ target: { value: 'image_generation' } });
    assert.equal(ui.value.version, 3);
    assert.equal(ui.value.catalog.format, 'openai');
    assert.equal(ui.value.catalog.endpoint_id, value.endpoints[0].id);
    assert.equal(ui.value.catalog.url, value.catalog.url);
    assert.equal(helpers.catalogFormatForEndpointProtocol('image_generation'), 'openai');
    assert.equal(helpers.canFetchConnectionModels(ui.value), true);
    const catalogSelect = all(ui.render(), (node) => node.type === 'select' && node.props.value === ui.value.catalog.endpoint_id)[0];
    assert.ok(all(catalogSelect, (node) => node.type === 'option').some((node) => node.props.value === value.endpoints[0].id));
    assert.match(renderToStaticMarkup(ui.render()), /https:\/\/image\.example\/v1\/images\/generations/);
    protocol().props.onChange({ target: { value: 'image_edit' } });
    assert.equal(ui.value.catalog.format, 'openai');
    assert.equal(helpers.catalogFormatForEndpointProtocol('image_edit'), 'openai');
    assert.match(renderToStaticMarkup(ui.render()), /https:\/\/image\.example\/v1\/images\/edits/);
});

test('an existing manual image-only channel can select its own endpoint for model lookup', () => {
    const endpoint = { ...helpers.newEndpoint(), protocol: 'image_generation', url: 'https://image.example' };
    const value = { version: 3, selection: 'configured', endpoints: [endpoint], catalog: { format: 'manual' } };
    const ui = fixture({ value });
    const formatSelect = all(ui.render(), (node) => node.type === 'select' && node.props.value === 'manual')[0];
    formatSelect.props.onChange({ target: { value: 'openai' } });
    const catalogSelect = all(ui.render(), (node) => node.type === 'select' && node.props.value === endpoint.id)[0];
    assert.ok(all(catalogSelect, (node) => node.type === 'option').some((node) => node.props.value === endpoint.id));
    assert.equal(ui.value.catalog.endpoint_id, endpoint.id);
    assert.equal(helpers.canFetchConnectionModels(ui.value), true);
    assert.deepEqual(JSON.parse(JSON.stringify(ui.value.endpoints)), JSON.parse(JSON.stringify(value.endpoints)));
});

test('changing an unrelated interface leaves the catalog source and parser alone', () => {
    const value = helpers.newConnectionConfig();
    value.endpoints = [
        { ...value.endpoints[0], protocol: 'messages', url: 'https://messages.example/v1' },
        { ...helpers.newEndpoint(), protocol: 'messages', url: 'https://image.example' },
    ];
    value.catalog = { format: 'anthropic', endpoint_id: value.endpoints[0].id, url: 'https://messages.example/v1/models' };
    const ui = fixture({ value });
    const protocolSelects = all(ui.render(), (node) => node.type === 'select' && node.props.id?.endsWith('-protocol'));
    protocolSelects[1].props.onChange({ target: { value: 'image_generation' } });
    assert.deepEqual(JSON.parse(JSON.stringify(ui.value.catalog)), value.catalog);
});

test('manual model maintenance remains an explicit choice when switching to images', () => {
    const value = helpers.newConnectionConfig();
    value.catalog = { format: 'manual' };
    const ui = fixture({ value });
    const protocolSelect = all(ui.render(), (node) => node.type === 'select' && node.props.id?.endsWith('-protocol'))[0];
    protocolSelect.props.onChange({ target: { value: 'image_generation' } });
    assert.deepEqual(JSON.parse(JSON.stringify(ui.value.catalog)), value.catalog);
    assert.equal(helpers.canFetchConnectionModels(ui.value), false);
});

test('background replay is an explicit Chat endpoint field and raises config version', () => {
    const endpoint = { ...helpers.newEndpoint(), url: 'https://image.example/v1', background_replay: true };
    const normalized = helpers.normalizeConnectionConfig({ version: 1, selection: 'configured', endpoints: [endpoint], catalog: { format: 'manual' } });
    assert.equal(normalized.version, 3);
    assert.equal(normalized.endpoints[0].background_replay, true);
});

test('background replay supports full URLs while retaining the existing compatibility gates', () => {
    const endpoint = {
        ...helpers.newEndpoint(),
        url: 'https://example.com/custom%2Fchat?tenant=a',
        url_mode: 'full',
        auth: 'api_key',
        headers: [{ header_key: 'X-Fixture', header_value: 'preserved' }],
    };
    const value = { version: 1, selection: 'configured', endpoints: [endpoint], catalog: { format: 'manual' } };
    const ui = fixture({ value });
    const checkbox = () => all(ui.render(), (node) => node.type === 'input' && node.props.type === 'checkbox')[0];

    assert.equal(checkbox().props.disabled, false);
    checkbox().props.onChange({ target: { checked: true } });
    assert.deepEqual(JSON.parse(JSON.stringify(ui.value)), { ...value, version: 3, endpoints: [{ ...endpoint, background_replay: true }] });

    for (const overrides of [
        { forward_mode: 'raw' },
        { forward_mode: 'passthrough' },
        { compatibility: 'mimo' },
        { compatibility: 'legacy' },
        { transport: 'catie_tasks' },
    ]) {
        const gatedUI = fixture({ value: {
            ...helpers.newConnectionConfig(),
            endpoints: [{ ...helpers.newEndpoint(), ...overrides }],
        } });
        const gatedCheckbox = all(gatedUI.render(), (node) => node.type === 'input' && node.props.type === 'checkbox')[0];
        assert.equal(gatedCheckbox.props.disabled, true, `gate should remain for ${JSON.stringify(overrides)}`);
    }
});

test('rerank is an explicit interface protocol without chat forwarding or compatibility controls', () => {
  const ui = fixture();
  const protocolSelect = all(ui.render(), (e) => e.type === 'select' && e.props.children?.some((child) => child?.props?.value === 'chat'))[0];
  protocolSelect.props.onChange({ target: { value: 'rerank' } });
  assert.equal(ui.value.endpoints[0].protocol, 'rerank');
  assert.equal(ui.value.catalog.format, 'openai');
  const options = all(ui.render(), (e) => e.type === 'option').map((e) => e.props.value);
  assert.ok(options.includes('rerank'));
  assert.ok(!options.includes('passthrough'));
  assert.ok(!options.includes('raw'));
  assert.ok(!options.includes('mimo'));
  assert.ok(!options.includes('legacy'));
  all(ui.render(), (e) => e.type === 'input' && e.props.type === 'url')[0].props.onChange({ target: { value: 'https://example.com/v1' } });
  const markup = renderToStaticMarkup(ui.render());
  assert.match(markup, /https:\/\/example\.com\/v1\/rerank/);
  assert.doesNotMatch(markup, /Compatibility/);
});

const CHANNEL_TYPES = { OpenAIEmbedding: 3 };

function testDialogFixture({ locale = 'en', overrides = {}, probeRun = null } = {}) {
    const messages = JSON.parse(read(`../public/locale/${locale}.json`));
    const translateFor = (namespace) => createTranslator({
        locale: locale.replace('_', '-'),
        messages,
        namespace,
        // 缺键会抛错：这样「界面显示原始 key」会直接变成测试失败。
        onError: (error) => { throw error; },
    });
    const noopMutation = { isPending: false, mutate: () => {}, mutateAsync: async () => ({}) };
    let stateIndex = 0;
    const { TestDialog } = load('../src/components/modules/channel/TestDialog.tsx', {
        react: {
            useState: (initial) => [stateIndex++ === 4 ? probeRun : initial, () => {}],
            useEffect: (effect) => { effect(); },
            useMemo: (factory) => factory(),
            useRef: (initial) => ({ current: initial }),
        },
        'next-intl': { useTranslations: (namespace) => translateFor(namespace) },
        'lucide-react': new Proxy({}, { get: () => 'span' }),
        '@/api/endpoints/channel': {
            ChannelType: CHANNEL_TYPES,
            useTestChannelModel: () => noopMutation,
            useChannelProbe: () => noopMutation,
            useCheckChannelKeys: () => noopMutation,
            useApplyChannelProbe: () => noopMutation,
        },
        '@/api/endpoints/group': { useGroupTestProgress: () => ({ data: undefined }) },
        '@/components/ui/button': { Button: 'button' },
        '@/components/ui/input': { Input: 'input' },
        './probe-results': load('../src/components/modules/channel/probe-results.ts'),
        '@/components/common/CopyButton': { CopyIconButton: ({ text }) => require('react').createElement('button', { type: 'button', 'aria-label': 'Copy response', 'data-copy-text': text }, 'Copy') },
        '@/components/common/Toast': { toast: { error: () => {}, success: () => {}, warning: () => {} } },
        '@/lib/utils': { cn: (...values) => values.filter(Boolean).join(' ') },
    });
    const channel = {
        id: 7,
        type: 1,
        model: 'gpt-4o-mini',
        custom_model: '',
        skip_model_test: false,
        keys: [{ id: 1, enabled: true, channel_key: 'sk-test' }],
        connection_config: undefined,
        ...overrides,
    };
    const element = TestDialog({ channel, availableModels: ['gpt-4o-mini'], onClose: () => {}, onKeysUnavailable: () => {} });
    return { element, markup: renderToStaticMarkup(element) };
}

for (const locale of ['en', 'zh_hans', 'zh_hant']) test(`${locale}: the merged test dialog renders three labelled sections with no raw keys`, () => {
    const { element, markup } = testDialogFixture({ locale });
    const messages = JSON.parse(read(`../public/locale/${locale}.json`));
    for (const section of Object.values(messages.channel.test.sections)) {
        // 分段标题必须是独立的标题元素（markup 里 & 会被转义，所以查元素树而不是字符串）。
        const heading = all(element, (node) => node.type === 'p' && node.props.children === section);
        assert.equal(heading.length, 1, `分段标题 ${section} 应恰好出现一次`);
    }
    assert.match(markup, /role="region"/);
    assert.match(markup, /aria-busy="false"/);
    assert.equal(markup.includes('channel.test.'), false);
    assert.equal(markup.includes('channel.probe.'), false);
    assert.equal(markup.includes('channel.detail.'), false);
    const buttons = all(element, (node) => node.type === 'button');
    assert.ok(buttons.length >= 3);
    assert.ok(buttons.every((button) => button.props.type === 'button'), '每个按钮都必须是 type=button');
    // 模型应答 / 协议与能力 / 逐 Key 三段各有一个运行按钮，且都没有被禁用。
    for (const section of Object.values(messages.channel.test.sections)) {
        const run = buttons.find((button) => Array.isArray(button.props.children)
            && button.props.children.some((child) => typeof child === 'string' && child.includes(section)));
        assert.ok(run, `缺少「${section}」的运行按钮`);
        assert.equal(run.props.disabled, false);
    }
});

test('legacy channels offer to apply probe results; migrated channels are diagnostic only', () => {
    const messages = JSON.parse(read('../public/locale/en.json'));
    const legacy = testDialogFixture();
    assert.ok(legacy.markup.includes(messages.channel.probe.apply));
    assert.equal(legacy.markup.includes(messages.channel.test.diagnosticOnly), false);

    const migrated = testDialogFixture({ overrides: { connection_config: { selection: 'same_protocol', endpoints: [], catalog: { format: 'manual' } } } });
    assert.equal(migrated.markup.includes(messages.channel.probe.apply), false);
    assert.ok(migrated.markup.includes(messages.channel.test.diagnosticOnly));
});

test('a channel without keys explains the gap and disables the per-key run button', () => {
    const messages = JSON.parse(read('../public/locale/en.json'));
    const { element, markup } = testDialogFixture({ overrides: { keys: [] } });
    assert.ok(markup.includes(messages.channel.test.noKeys));
    const perKey = all(element, (node) => node.type === 'button'
        && Array.isArray(node.props.children)
        && node.props.children.some((child) => typeof child === 'string' && child.includes(messages.channel.test.sections.keys)));
    assert.equal(perKey.length, 1);
    assert.equal(perKey[0].props.disabled, true);
});

test('channel detail keeps a single test entry and drops the retired parallel buttons', () => {
    const card = read('../src/components/modules/channel/CardContent.tsx');
    assert.match(card, /<TestDialog/);
    assert.doesNotMatch(card, /ProbeDialog/);
    assert.doesNotMatch(card, /testModel\.probe|actions\.checkKeys/);
    assert.equal(fs.existsSync(new URL('../src/components/modules/channel/ProbeDialog.tsx', import.meta.url)), false);
});

test('channel detail metrics use two readable columns on narrow screens', () => {
    const card = read('../src/components/modules/channel/CardContent.tsx');
    assert.match(card, /grid grid-cols-2 gap-2 sm:grid-cols-3 sm:gap-3/);
});

test('connection details distinguish HEAD reachability from real request timings', () => {
    const card = read('../src/components/modules/channel/CardContent.tsx');
    const api = read('../src/api/endpoints/channel.ts');
    assert.match(card, /useChannelConnectionDiagnostics/);
    assert.match(card, /connectionDiagnostics\?\.connectivity/);
    assert.match(card, /connectionDiagnostics\?\.recent_requests/);
    assert.match(card, /first_body_byte_at/);
    assert.match(card, /first_effective_output_at/);
    assert.match(card, /preparation_at/);
    assert.doesNotMatch(api, /url_fingerprint/);

    for (const locale of ['en', 'zh_hans', 'zh_hant']) {
        const messages = JSON.parse(read(`../public/locale/${locale}.json`));
        const labels = messages.channel.detail.endpointDiagnostics;
        assert.ok(labels.connectivity);
        assert.ok(labels.headHint);
        assert.ok(labels.realRequests);
        assert.ok(labels.firstBody);
        assert.ok(labels.firstOutput);
    }
});

const mixedProbe = {
    id: 11, model_name: 'robin-3.1-pro', channel_id: 7, key_id: 1, applied: false,
    results: [
        { endpoint_id: 'gemini-one', kind: 'protocol', item: 'protocol_gemini', verdict: 'pass', status_code: 200 },
        { endpoint_id: 'gemini-one', kind: 'capability', item: 'tool_calling', verdict: 'fail', status_code: 200, summary: 'verify_tool was not called', detail: '{"candidates":[{"content":{"parts":[{"text":"Cannot fulfill this request"}]}}]}' },
        { endpoint_id: 'chat-two', kind: 'protocol', item: 'protocol_chat', verdict: 'pass', status_code: 200 },
        { endpoint_id: 'chat-two', kind: 'capability', item: 'tool_calling', verdict: 'pass', status_code: 200, detail: '{"choices":[{"message":{"tool_calls":[{"function":{"name":"verify_tool","arguments":"{}"}}]}}]}' },
    ],
};
test('mixed protocol results stay in their own named interface groups after reordering', () => {
    const { markup } = testDialogFixture({ probeRun: mixedProbe, overrides: { connection_config: {
        endpoints: [
            { id: 'chat-two', protocol: 'chat', url: 'https://example.com/v1', url_mode: 'base' },
            { id: 'gemini-one', protocol: 'gemini', url: 'https://example.com/v1beta', url_mode: 'base' },
        ], catalog: { format: 'manual' },
    } } });
    assert.match(markup, /data-probe-endpoint="gemini-one"/);
    assert.match(markup, /data-probe-endpoint="chat-two"/);
    assert.match(markup, /Gemini generateContent/);
    assert.match(markup, /Chat Completions/);
    assert.match(markup, /robin-3.1-pro/);
    assert.doesNotMatch(markup, /[12] · Capability/);
    assert.match(markup, /<details/);
});
test('a long response cannot impose a minimum width on the test dialog', () => {
    const { markup } = testDialogFixture({ probeRun: { ...mixedProbe, results: [{
        ...mixedProbe.results[1], detail: 'x'.repeat(5000),
    }] } });
    assert.match(markup, /min-w-0/);
    assert.match(markup, /\[overflow-wrap:anywhere\]/);
    const card = read('../src/components/modules/channel/CardContent.tsx');
    assert.match(card, /h-\[min\(85dvh,52rem\)\]/);
    assert.match(card, /overflow-hidden/);
});

test('older capability history is not assigned a protocol by guessing the channel default', () => {
    const group = load('../src/components/modules/channel/probe-results.ts').groupProbeResults;
    const result=group([{kind:'protocol',item:'protocol_responses',verdict:'pass'},{kind:'capability',item:'tool_calling',verdict:'pass'},{kind:'capability',item:'models',verdict:'pass'}]);
    assert.equal(result.length,3);
    assert.equal(result[0].protocol,'responses');
    assert.equal(result[1].protocol,undefined);
    assert.equal(result[2].catalog,true);
});

test('new legacy results retain the actual protocol chosen for each capability', () => {
    const group = load('../src/components/modules/channel/probe-results.ts').groupProbeResults;
    const result=group([{kind:'protocol',item:'protocol_chat',verdict:'pass',protocol:'chat'},{kind:'capability',item:'tool_calling',verdict:'pass',protocol:'chat'},{kind:'capability',item:'web_search',verdict:'pass',protocol:'responses'}]);
    assert.equal(result[0].rows.length,2);
    assert.equal(result[1].protocol,'responses');
});

test('actual protocol metadata takes precedence over a retained legacy protocol item', () => {
    const group=load('../src/components/modules/channel/probe-results.ts').groupProbeResults;
    assert.equal(group([{endpoint_id:'cf',protocol:'cloudflare',kind:'protocol',item:'protocol_chat',verdict:'pass'}])[0].protocol,'cloudflare');
});
