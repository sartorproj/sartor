// Calculates the contrast and the colour-blindness tables of design-system.md from tokens.json.
// Usage: node docs/ux-redesign/check-colors.mjs > docs/ux-redesign/color-checks.md
// It exits with 1 when a pair misses its minimum.
import { readFileSync } from 'node:fs';

const tokens = JSON.parse(readFileSync(new URL('tokens.json', import.meta.url)));
const hex = (value) => value.replace(/^\{(\w+)\.(\w+)\}$/, (_, ramp, step) => tokens.palette[ramp][step]);
const resolve = (theme) => Object.fromEntries(Object.entries(theme).map(([name, value]) => [name, hex(value)]));
const themes = { light: resolve(tokens.light), dark: resolve(tokens.dark) };
const linear = (hex) => [1, 3, 5].map((i) => parseInt(hex.slice(i, i + 2), 16) / 255).map((c) => (c <= 0.04045 ? c / 12.92 : ((c + 0.055) / 1.055) ** 2.4));
const luminance = ([r, g, b]) => 0.2126 * r + 0.7152 * g + 0.0722 * b;
const contrast = (a, b) => {
  const [hi, lo] = [a, b].map((c) => luminance(linear(c))).sort((x, y) => y - x);
  return (hi + 0.05) / (lo + 0.05);
};

// Machado, Oliveira and Fernandes 2009, severity 1.0, on linear RGB.
const VISION = {
  normal: [[1, 0, 0], [0, 1, 0], [0, 0, 1]],
  protanopia: [[0.152286, 1.052583, -0.204868], [0.114503, 0.786281, 0.099216], [-0.003882, -0.048116, 1.051998]],
  deuteranopia: [[0.367322, 0.860646, -0.227968], [0.280085, 0.672501, 0.047413], [-0.01182, 0.04294, 0.968881]],
  tritanopia: [[1.255528, -0.076749, -0.178779], [-0.078411, 0.930809, 0.147602], [0.004733, 0.691367, 0.3039]],
};
const seen = (hex, m) => m.map((row) => Math.min(1, Math.max(0, row.reduce((sum, k, i) => sum + k * linear(hex)[i], 0))));
const lab = ([r, g, b]) => {
  const f = (t) => (t > 216 / 24389 ? Math.cbrt(t) : (24389 / 27 * t + 16) / 116);
  const [x, y, z] = [(0.4124564 * r + 0.3575761 * g + 0.1804375 * b) / 0.95047, 0.2126729 * r + 0.7151522 * g + 0.072175 * b, (0.0193339 * r + 0.119192 * g + 0.9503041 * b) / 1.08883].map(f);
  return [116 * y - 16, 500 * (x - y), 200 * (y - z)];
};
function ciede2000([L1, a1, b1], [L2, a2, b2]) {
  const rad = Math.PI / 180;
  const mean7 = ((Math.hypot(a1, b1) + Math.hypot(a2, b2)) / 2) ** 7;
  const G = 0.5 * (1 - Math.sqrt(mean7 / (mean7 + 25 ** 7)));
  const [p1, p2] = [a1 * (1 + G), a2 * (1 + G)];
  const [C1, C2] = [Math.hypot(p1, b1), Math.hypot(p2, b2)];
  const hue = (a, b) => (a === 0 && b === 0 ? 0 : (Math.atan2(b, a) / rad + 360) % 360);
  const [h1, h2] = [hue(p1, b1), hue(p2, b2)];
  const both = C1 * C2 !== 0;
  const dh = !both ? 0 : Math.abs(h2 - h1) <= 180 ? h2 - h1 : h2 > h1 ? h2 - h1 - 360 : h2 - h1 + 360;
  const dH = 2 * Math.sqrt(C1 * C2) * Math.sin((dh / 2) * rad);
  const [L, C] = [(L1 + L2) / 2, (C1 + C2) / 2];
  const h = !both ? h1 + h2 : Math.abs(h1 - h2) <= 180 ? (h1 + h2) / 2 : h1 + h2 < 360 ? (h1 + h2 + 360) / 2 : (h1 + h2 - 360) / 2;
  const T = 1 - 0.17 * Math.cos((h - 30) * rad) + 0.24 * Math.cos(2 * h * rad) + 0.32 * Math.cos((3 * h + 6) * rad) - 0.2 * Math.cos((4 * h - 63) * rad);
  const SL = 1 + (0.015 * (L - 50) ** 2) / Math.sqrt(20 + (L - 50) ** 2);
  const [SC, SH] = [1 + 0.045 * C, 1 + 0.015 * C * T];
  const RT = -Math.sin(60 * Math.exp(-(((h - 275) / 25) ** 2)) * rad) * 2 * Math.sqrt(C ** 7 / (C ** 7 + 25 ** 7));
  const [l, c, hh] = [(L2 - L1) / SL, (C2 - C1) / SC, dH / SH];
  return Math.sqrt(l * l + c * c + hh * hh + RT * c * hh);
}

const TEXT = ['foreground', 'muted-foreground', 'link', 'success', 'warning', 'danger', 'frees', 'adds'];
const SURFACES = ['background', 'nav', 'panel', 'popover', 'sunk', 'hover', 'accent', 'selected'];
const SOFT = ['selected', 'success-soft', 'warning-soft', 'danger-soft'];
const ON_COLOR = [
  ...['primary', 'primary-hover', 'primary-active'].map((b) => ['primary-foreground', b]),
  ...['danger-solid', 'danger-solid-hover'].map((b) => ['danger-foreground', b]),
  ['inverse-foreground', 'inverse'],
  ...['success', 'warning', 'danger'].map((t) => [t, `${t}-soft`]),
  ...SOFT.flatMap((b) => [['foreground', b], ['muted-foreground', b], ['link', b]]),
];
const UI_SURFACES = ['background', 'panel', 'popover', 'sunk'];
const UI = ['input', 'ring', 'chart-usage', 'chart-requested', 'chart-limit', 'chart-bar', 'chart-frees', 'chart-adds', 'success-mark', 'warning-mark', 'danger-mark'];
const DECORATION = ['border', 'line', 'chart-grid', 'chart-area', 'chart-track', 'disabled-foreground'];
// Areas and lines that only their colour and a label tell apart, and pairs that always have an icon and a word too.
const APART = [['chart-frees', 'chart-adds'], ['frees', 'adds'], ['chart-usage', 'chart-requested'], ['chart-usage', 'frees'], ['chart-usage', 'adds'], ['chart-requested', 'frees'], ['chart-requested', 'adds'], ['chart-bar', 'chart-requested'], ['chart-bar', 'chart-frees'], ['chart-bar', 'chart-adds'], ['chart-usage', 'chart-frees'], ['chart-usage', 'chart-bar']];
const WITH_ICON = [['success', 'danger'], ['success', 'warning'], ['warning', 'danger'], ['warning', 'adds'], ['warning-mark', 'chart-adds'], ['success-mark', 'danger-mark'], ['success-mark', 'warning-mark'], ['warning-mark', 'danger-mark'], ['link', 'success'], ['chart-requested', 'chart-limit'], ['success-soft', 'danger-soft'], ['success-soft', 'warning-soft'], ['warning-soft', 'danger-soft'], ['selected', 'success-soft']];
const MINIMUM = { text: 4.5, ui: 3, apart: 11 };

let failed = 0;
const cell = (value, min) => {
  if (value >= min) return value.toFixed(2);
  failed++;
  return `**${value.toFixed(2)} ✗**`;
};
const table = (head, rows) => [`| ${head.join(' | ')} |`, `|${head.map((_, i) => (i ? '---:' : '---')).join('|')}|`, ...rows.map((r) => `| ${r.join(' | ')} |`)].join('\n');
const names = (list) => list.map((n) => `\`${n}\``);

const out = ['# Colour checks', '', 'Made by [`check-colors.mjs`](check-colors.mjs) from [`tokens.json`](tokens.json). Don\'t edit it by hand.', ''];
for (const [mode, t] of Object.entries(themes)) {
  const title = mode[0].toUpperCase() + mode.slice(1);
  out.push(`## ${title}: text on surfaces`, '', `WCAG 2.2 AA for text of any size: at least ${MINIMUM.text}.`, '', table(['Text', ...names(SURFACES)], TEXT.map((a) => [`\`${a}\``, ...SURFACES.map((s) => cell(contrast(t[a], t[s]), MINIMUM.text))])), '');
  out.push(`## ${title}: text on colour`, '', `At least ${MINIMUM.text}.`, '', table(['Text', 'On', 'Contrast'], ON_COLOR.map(([a, b]) => [`\`${a}\``, `\`${b}\``, cell(contrast(t[a], t[b]), MINIMUM.text)])), '');
  out.push(`## ${title}: controls, icons and lines of charts`, '', `WCAG 2.2 AA for what isn't text: at least ${MINIMUM.ui}.`, '', table(['Colour', ...names(UI_SURFACES)], UI.map((a) => [`\`${a}\``, ...UI_SURFACES.map((s) => cell(contrast(t[a], t[s]), MINIMUM.ui))])), '');
  out.push(`## ${title}: without a minimum`, '', 'Lines and areas that only group things, areas that always have a label on or next to them, the edge of a button whose word says what it is, and the text of controls that are off. Nothing depends on seeing them.', '', table(['Colour', ...names(UI_SURFACES)], DECORATION.map((a) => [`\`${a}\``, ...UI_SURFACES.map((s) => contrast(t[a], t[s]).toFixed(2))])), '');
  const distances = (pairs, show) => table(['Pair', ...Object.keys(VISION)], pairs.map(([a, b]) => [`\`${a}\` and \`${b}\``, ...Object.values(VISION).map((m) => show(ciede2000(lab(seen(t[a], m)), lab(seen(t[b], m)))))]));
  out.push(`## ${title}: colours that have to be told apart`, '', `The distance (CIEDE2000) as people with each kind of colour blindness see it, simulated after Machado et al. 2009. At least ${MINIMUM.apart}. They also differ in a sign, a label or the kind of line.`, '', distances(APART, (d) => cell(d, MINIMUM.apart)), '');
  out.push(`## ${title}: colours that always come with an icon and a word, or with another kind of line`, '', 'Some of these look alike to some people, or to everybody. That is why none of them may ever stand alone.', '', distances(WITH_ICON, (d) => d.toFixed(2)), '');
}
out.push(failed ? `${failed} pairs miss their minimum.` : 'No pair misses its minimum.');
console.log(out.join('\n'));
process.exitCode = failed ? 1 : 0;
