// SPDX-License-Identifier: AGPL-3.0-or-later

// What the client reports is the build target ("darwin"); what people
// call it is the product name. One place, so the list, the drawer and
// the approval queue agree.
const NAMES: Record<string, string> = {
  darwin: 'macOS',
  windows: 'Windows',
  linux: 'Linux',
  ios: 'iOS',
  android: 'Android',
  freebsd: 'FreeBSD',
};

export function osName(os: string | undefined | null): string {
  if (!os) return '—';
  return NAMES[os.toLowerCase()] ?? os;
}
