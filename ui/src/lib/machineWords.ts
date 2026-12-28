/**
 * Finds text written for a machine inside text shown to people: snake_case
 * words, dotted setting keys, bare HTTP statuses, Go error prefixes and dot
 * separators. Only tests use it.
 */

/** File names, products, sites and sample addresses that people know by a dotted name. */
const knownNames = /^(?:connectors\.yaml|agent_sources\.yaml|config\.yaml|tools\.yaml|incident\.io|accounts\.google\.com|docs\.versusincident\.com|(?:[a-z]+\.)?(?:example\.(?:com|org)|acme\.com|contoso\.com))$/;

const patterns = [
  /[A-Za-z][A-Za-z0-9]*(?:_[A-Za-z0-9]+)+/g,
  /\b[a-z][a-z0-9]*(?:\.[a-z][a-z0-9_]+)+\b/g,
  /\bHTTP [1-5]\d\d\b/g,
  /\b(?:context deadline exceeded|dial tcp|\[object Object\]|undefined|NaN)\b/g,
  // One dot separates; a run of them masks a secret.
  /(?<![·•∙])[·•∙](?![·•∙])/g,
];

/** The machine words in `text`, without the ones people copy as they are. */
export function machineWords(text: string): string[] {
  return patterns.flatMap((pattern) => [...text.matchAll(pattern)].map((match) => match[0])).filter((word) => !knownNames.test(word));
}
