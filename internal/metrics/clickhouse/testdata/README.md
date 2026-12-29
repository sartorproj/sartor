Table definitions the queries are tested against. Copied unchanged:

- `otelcol`: [clickhouseexporter v0.167.0](https://github.com/open-telemetry/opentelemetry-collector-contrib/tree/v0.167.0/exporter/clickhouseexporter/internal/sqltemplates)
  of the OpenTelemetry collector (Apache License 2.0).
- `clickstack`: the gauge and sum tables of ClickStack (HyperDX),
  [00003_otel_metrics.sql](https://github.com/hyperdxio/hyperdx/blob/0a6d5c844bc94d9d938f61492c5787068bc54b89/docker/otel-collector/schema/seed/00003_otel_metrics.sql)
  (MIT License, Copyright (c) 2023 DeploySentinel, Inc.).

Written for these tests:

- `signoz`: the columns and sorting keys the queries use of the metrics tables
  that SigNoz's collector fills. The tests add a Distributed table to each, as
  in a SigNoz installation.
