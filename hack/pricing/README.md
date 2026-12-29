# Built-in prices

This command generates [`internal/pricing/prices.json`](../../internal/pricing/prices.json), the price per CPU core and per GiB of memory that the savings endpoints use with `pricingProvider`. Run it from the repository root, then review the diff:

```bash
go run ./hack/pricing
go test ./hack/pricing ./internal/pricing
```

It downloads about 6 GB of AWS price lists (filtered on the fly, nothing is stored) and needs no credentials. It writes nothing when a provider cannot be read, and prints the regions it leaves out.

## Sources

| Provider | Source | Machine types |
|----------|--------|---------------|
| AWS | [EC2 price list](https://docs.aws.amazon.com/awsaccountbilling/latest/aboutv2/price-changes.html) of each region, shared tenancy, Linux, on demand | `c7i.xlarge`, `m7i.xlarge`, `r7i.xlarge` |
| Azure | [Retail Prices API](https://learn.microsoft.com/rest/api/cost-management/retail-prices/azure-retail-prices), Linux, pay as you go | `Standard_D4ls_v6`, `Standard_D4s_v6`, `Standard_E4s_v6` |
| Google Cloud | [General-purpose machine type pricing](https://cloud.google.com/products/compute/pricing/general-purpose), "Default" price per hour | `n4-highcpu-4`, `n4-standard-4`, `n4-highmem-4` |

The Azure API does not return machine sizes; they come from the [size documentation](https://learn.microsoft.com/azure/virtual-machines/sizes/overview) of the three series.

Every row of `prices.json` has the URL it was read from (`source`), the day it was read (`asOf`), and the list prices of the three machines (`machines`), so it can be checked without running the command.

## Method

The providers publish prices of machines, not of cores and GiB. The three machine types are the compute-, general- and memory-optimized sizes of one current generation: 4 vCPUs each, with 2, 4 and 8 GiB per vCPU. The two unit prices are the least-squares solution, per region, of

```text
machine price per hour = vCPUs x price per vCPU + GiB x price per GiB
```

For AWS `us-east-1`, 0.1785, 0.2016 and 0.2646 USD give 0.03675 USD per vCPU and 0.003637 USD per GiB. The fitted prices of the three machines differ from their list prices by at most 3.3% for AWS, 5.3% for Azure and 0.01% for Google Cloud over all regions, as of 2026-12-28. A region is left out when a machine type has no price there, or when the difference is above 10%.

Google Cloud also publishes a price per vCPU and per GiB, but for custom machine types, which cost more than the predefined ones. The fit to the predefined types avoids that premium.

## Changing machine types

Edit `providers` in `main.go` (and `azureSizes` in `azure.go`), and update the tables above and in the [API reference](../../docs/api-reference.md#built-in-prices). Keep three sizes of one generation that differ in memory per vCPU.
