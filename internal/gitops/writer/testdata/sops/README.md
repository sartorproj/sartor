Files encrypted with [SOPS](https://github.com/getsops/sops) 3.13.3 for a throwaway age key that isn't kept. The only secret in them is the word `example`.

| File | Encrypted |
|---|---|
| `values.yaml`, `values.json` | Every value |
| `values-partly.yaml` | `password`, with `--encrypted-regex` |
| `values-mac-only.yaml` | `password`, with `--mac-only-encrypted` |
| `values-nothing-encrypted.yaml` | Nothing, because the regex matches no key. The file still has a checksum |
| `manifests.yaml` | The Secret between other resources |
| `patch.yaml` | One annotation |
