export type YamlValue = string | number | boolean | null | undefined | YamlValue[] | { [key: string]: YamlValue };

const PLAIN = /^[A-Za-z0-9_/]([A-Za-z0-9_./:@-]*[A-Za-z0-9_./@-])?$/;
// Read as a number, a date, a boolean or null when it is not quoted; YAML 1.1 parsers know more of them than 1.2 ones.
const OTHER_TYPE = /^(\d[\d_.:eExXoOa-fA-F+-]*|y|n|yes|no|on|off|true|false|null)$/i;

function scalar(value: string | number | boolean): string {
  return typeof value === 'string' && (!PLAIN.test(value) || OTHER_TYPE.test(value)) ? JSON.stringify(value) : String(value);
}

const isEmpty = (value: object) => Object.values(value).every((v) => v === undefined || v === null);

function lines(value: YamlValue[] | { [key: string]: YamlValue }, indent: string): string[] {
  const list = Array.isArray(value);
  return Object.entries(value).flatMap(([key, v]) => {
    if (v === undefined || v === null) return [];
    const start = `${indent}${list ? '-' : `${scalar(key)}:`}`;
    if (typeof v !== 'object') return [`${start} ${scalar(v)}`];
    if (isEmpty(v)) return [`${start} ${Array.isArray(v) ? '[]' : '{}'}`];
    const nested = lines(v, `${indent}  `);
    return list ? [`${start} ${nested[0].trimStart()}`, ...nested.slice(1)] : [start, ...nested];
  });
}

/** Block YAML; undefined and null values are left out, and strings are quoted where they would be read as something else. */
export function toYaml(value: { [key: string]: YamlValue }): string {
  return `${lines(value, '').join('\n')}\n`;
}
