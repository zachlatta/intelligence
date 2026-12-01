// What a session's name may be, shared by the session page's rename box (header) and the start
// page's Active sessions list (sessionlist). The server checks the same: 1 to 200 bytes trimmed.

export const renameMaxBytes = 200;

// renameProblem says what is wrong with a proposed name, or "" when it can be saved.
export function renameProblem(raw: string): string {
  const t = raw.trim();
  if (!t) return "Enter a name.";
  if (new TextEncoder().encode(t).length > renameMaxBytes) return `Keep the name to ${renameMaxBytes} bytes or fewer.`;
  return "";
}
