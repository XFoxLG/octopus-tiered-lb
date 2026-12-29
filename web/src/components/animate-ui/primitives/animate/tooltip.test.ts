import assert from 'node:assert/strict';
import fs from 'node:fs';
import test from 'node:test';
import vm from 'node:vm';
import ts from 'typescript';

const source = fs.readFileSync(new URL('./tooltip.tsx', import.meta.url), 'utf8');

function loadTooltipProvider() {
  const contexts: Array<{ value: unknown }> = [];
  const stateSlots: Array<{ current: unknown }> = [];
  const timers: Array<{
    callback: () => void;
    delay: number;
    cleared: boolean;
  }> = [];
  let nextId = 0;

  const React = {
    __esModule: true,
    useId: () => `tooltip-${++nextId}`,
    useState<T>(initial: T) {
      const slot = { current: initial };
      stateSlots.push(slot);
      const setState = (next: T | ((current: T) => T)) => {
        slot.current =
          typeof next === 'function'
            ? (next as (current: T) => T)(slot.current)
            : next;
      };
      return [initial, setState] as const;
    },
    useRef: <T>(initial: T) => ({ current: initial }),
    useCallback: <T extends (...args: never[]) => unknown>(callback: T) =>
      callback,
    useEffect: () => {},
    useLayoutEffect: () => {},
    useImperativeHandle: () => {},
  };

  const getStrictContext = () => {
    let value: unknown;
    const Provider = (props: { value: unknown }) => {
      value = props.value;
      return null;
    };
    Provider.isContextProvider = true;
    contexts.push({
      get value() {
        return value;
      },
      set value(next: unknown) {
        value = next;
      },
    });
    return [Provider, () => value] as const;
  };

  const jsx = (type: unknown, props: { value?: unknown }) => {
    if (
      typeof type === 'function' &&
      (type as { isContextProvider?: boolean }).isContextProvider
    ) {
      return type(props);
    }
    return null;
  };

  const evaluatedModule = { exports: {} as Record<string, unknown> };
  const compiled = ts.transpileModule(source, {
    compilerOptions: {
      module: ts.ModuleKind.CommonJS,
      target: ts.ScriptTarget.ES2022,
      jsx: ts.JsxEmit.ReactJSX,
    },
  });

  const window = {
    setTimeout(callback: () => void, delay: number) {
      const timer = { callback, delay, cleared: false };
      timers.push(timer);
      return timer;
    },
    clearTimeout(timer: { cleared: boolean }) {
      timer.cleared = true;
    },
  };

  vm.runInNewContext(compiled.outputText, {
    module: evaluatedModule,
    exports: evaluatedModule.exports,
    require(specifier: string) {
      if (specifier === 'react') return React;
      if (specifier === 'react/jsx-runtime') {
        return { jsx, jsxs: jsx, Fragment: Symbol('Fragment') };
      }
      if (specifier === 'motion/react') {
        return {
          motion: { create: (component: unknown) => component },
        };
      }
      if (specifier === '@floating-ui/react') {
        return {
          useFloating: () => ({
            refs: { setReference: () => {}, setFloating: () => {} },
            x: 0,
            y: 0,
            strategy: 'absolute',
            context: { placement: 'top' },
            update: () => {},
          }),
          autoUpdate: () => {},
          offset: () => {},
          flip: () => {},
          shift: () => {},
          arrow: () => {},
          FloatingPortal: () => null,
          FloatingArrow: () => null,
        };
      }
      if (specifier === '@/lib/get-strict-context') return { getStrictContext };
      if (specifier === '@/components/animate-ui/primitives/animate/slot') {
        return { Slot: () => null };
      }
      throw new Error(`Unexpected dependency ${specifier}`);
    },
    window,
    console,
    Symbol,
  });

  const TooltipProvider = evaluatedModule.exports.TooltipProvider as (props: {
    children: null;
    openDelay: number;
    closeDelay: number;
  }) => unknown;
  TooltipProvider({ children: null, openDelay: 700, closeDelay: 300 });

  return {
    globalContext: contexts[0]?.value as {
      showTooltip: (data: Record<string, unknown>) => void;
      updateTooltip: (
        id: string,
        update: Record<string, unknown>,
      ) => void;
    },
    stateSlots,
    timers,
  };
}

test('delayed tooltip opens with content updated after scheduling', () => {
  const { globalContext, stateSlots, timers } = loadTooltipProvider();
  const oldContent = { children: 'old content' };
  const newContent = { children: 'new content' };

  globalContext.showTooltip({
    id: 'tooltip-id',
    contentProps: oldContent,
    contentAsChild: false,
    rect: {},
    side: 'top',
    sideOffset: 0,
    align: 'center',
    alignOffset: 0,
  });
  assert.equal(timers.length, 1);
  assert.equal(timers[0].delay, 700);

  globalContext.updateTooltip('tooltip-id', {
    contentProps: newContent,
    contentAsChild: false,
  });
  timers[0].callback();

  const currentTooltip = stateSlots[0]?.current as {
    contentProps: { children: string };
  };
  assert.equal(currentTooltip.contentProps.children, 'new content');
});

test('visible tooltip updates its content without being reopened', () => {
  const { globalContext, stateSlots, timers } = loadTooltipProvider();
  const oldContent = { children: 'visible old content' };
  const newContent = { children: 'visible new content' };

  globalContext.showTooltip({
    id: 'visible-tooltip-id',
    contentProps: oldContent,
    contentAsChild: false,
    rect: {},
    side: 'top',
    sideOffset: 0,
    align: 'center',
    alignOffset: 0,
  });
  assert.equal(timers.length, 1);
  timers[0].callback();
  assert.equal(
    (stateSlots[0]?.current as { contentProps: { children: string } })
      .contentProps.children,
    'visible old content',
  );

  globalContext.updateTooltip('visible-tooltip-id', {
    contentProps: newContent,
    contentAsChild: false,
  });

  const currentTooltip = stateSlots[0]?.current as {
    contentProps: { children: string };
  };
  assert.equal(currentTooltip.contentProps.children, 'visible new content');
});
