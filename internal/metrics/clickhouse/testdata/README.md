Table definitions the queries are tested against, copied unchanged:

- `otelcol`: [clickhouseexporter v0.167.0](https://github.com/open-telemetry/opentelemetry-collector-contrib/tree/v0.167.0/exporter/clickhouseexporter/internal/sqltemplates)
  of the OpenTelemetry collector (Apache License 2.0).
- `clickstack`: the gauge and sum tables of ClickStack (HyperDX),
  [00003_otel_metrics.sql](https://github.com/hyperdxio/hyperdx/blob/0a6d5c844bc94d9d938f61492c5787068bc54b89/docker/otel-collector/schema/seed/00003_otel_metrics.sql)
  (MIT License, Copyright (c) 2023 DeploySentinel, Inc.).
