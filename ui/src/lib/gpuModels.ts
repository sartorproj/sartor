/** The GPU models Sartor knows, by the name spec.pricing.gpus and the recommendations use. */
const NAMES: Record<string, string> = {
  t4: 'T4',
  'v100-16gb': 'V100 16 GB',
  'v100-32gb': 'V100 32 GB',
  a10: 'A10',
  a10g: 'A10G',
  a30: 'A30',
  l4: 'L4',
  l40s: 'L40S',
  'a100-40gb': 'A100 40 GB',
  'a100-80gb': 'A100 80 GB',
  'h100-80gb': 'H100 80 GB SXM',
  'h100-pcie-80gb': 'H100 80 GB PCIe',
  'h100-94gb': 'H100 NVL 94 GB',
  h200: 'H200 141 GB',
  b200: 'B200 180 GB',
  b300: 'B300 288 GB',
  'rtx-pro-4500': 'RTX PRO 4500 Server Edition',
  'rtx-pro-6000': 'RTX PRO 6000 Server Edition',
};

export const GPU_MODELS = Object.entries(NAMES).map(([key, name]) => ({ key, name }));

/** A known model by its name, any other as the metrics call it, without the brand. */
export function gpuModelName(model: string): string {
  return Object.hasOwn(NAMES, model) ? NAMES[model] : model.replace(/^(nvidia|tesla)[\s-]+/i, '').replace(/^tesla[\s-]+/i, '');
}
