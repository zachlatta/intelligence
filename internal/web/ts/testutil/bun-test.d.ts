// Minimal ambient declarations for Bun's built-in test runner and Node built-ins used by
// internal/web/ts/*.test.ts, so tsconfig.strict.json can type-check tests without adding @types/*
// dependencies to package.json.
declare module "bun:test" {
  export function describe(name: string, fn: () => void): void;
  export function test(name: string, fn: () => void | Promise<void>): void;
  export function it(name: string, fn: () => void | Promise<void>): void;
  export function beforeAll(fn: () => void | Promise<void>): void;
  export function beforeEach(fn: () => void | Promise<void>): void;
  export function afterEach(fn: () => void | Promise<void>): void;

  export interface Matchers<T> {
    toBe(expected: unknown): void;
    toEqual(expected: unknown): void;
    toStrictEqual(expected: unknown): void;
    toBeTruthy(): void;
    toBeFalsy(): void;
    toBeNull(): void;
    toBeUndefined(): void;
    toBeDefined(): void;
    toContain(expected: unknown): void;
    toContainEqual(expected: unknown): void;
    toMatch(expected: RegExp | string): void;
    toHaveLength(expected: number): void;
    toBeGreaterThan(expected: number): void;
    toBeGreaterThanOrEqual(expected: number): void;
    toBeCloseTo(expected: number, numDigits?: number): void;
    toThrow(expected?: RegExp | string): void;
    not: Matchers<T>;
    rejects: {
      toThrow(expected?: RegExp | string): Promise<void>;
    };
  }

  export function expect<T>(actual: T): Matchers<T>;
}

declare module "node:fs" {
  export function readFileSync(path: string, encoding: "utf8"): string;
  export function readdirSync(path: string): string[];
}

declare module "node:url" {
  export function fileURLToPath(url: string | URL): string;
}

declare module "node:vm" {
  export function createContext(contextObject?: Record<string, unknown>): Record<string, unknown>;
  export function runInContext(code: string, contextObject: Record<string, unknown>): unknown;
}

declare const process: {
  env: Record<string, string | undefined>;
};

declare const Bun: {
  Transpiler: new (opts?: { loader?: "ts" | "tsx" | "js" | "jsx" }) => {
    transformSync(code: string): string;
  };
  build(opts: { entrypoints: string[]; target?: "browser" | "bun" | "node"; format?: "iife" | "esm" | "cjs"; minify?: boolean }): Promise<{
    success: boolean;
    logs: unknown[];
    outputs: { text(): Promise<string> }[];
  }>;
};

// The scheduler react-dom queues its work on, installed with it; it has no types of its own.
declare module "scheduler" {
  export const unstable_IdlePriority: number;
  export const unstable_NormalPriority: number;
  export function unstable_scheduleCallback(priority: number, callback: () => void): unknown;
}
