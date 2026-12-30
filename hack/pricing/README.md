# Built-in prices

This command generates [`internal/pricing/prices.json`](../../internal/pricing/prices.json), the price per CPU core and per GiB of memory that the savings endpoints use with `pricingProvider`, and [`internal/pricing/gpu_machines.json`](../../internal/pricing/gpu_machines.json), the prices of [machines with GPUs](#machines-with-gpus). Run it from the repository root, then review the diff:

```bash
go run ./hack/pricing
go test ./hack/pricing ./internal/pricing ./internal/gpu
```

It downloads about 6 GB of AWS price lists for each of the two files (filtered on the fly, nothing is stored) and needs no credentials. `-out=` or `-gpu-out=` without a value skips one file. It doesn't write a file when a provider cannot be read, and prints the regions it leaves out.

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

## Machines with GPUs

`gpu_machines.json` has whole machines and their list prices, without a fit: the price of a GPU can't be told apart from that of its machine.

| Provider | Source of the prices | Source of the sizes |
|----------|----------------------|---------------------|
| AWS | The EC2 price list above | [Accelerated computing instances](https://docs.aws.amazon.com/ec2/latest/instancetypes/ac.html) |
| Azure | The Retail Prices API above, all sizes that start with `Standard_N` | [GPU accelerated sizes](https://learn.microsoft.com/azure/virtual-machines/sizes/overview#gpu-accelerated) |
| Google Cloud | [Accelerator-optimized machine type pricing](https://cloud.google.com/products/compute/pricing/accelerator-optimized), "Price (USD)" per hour | The same page |

The machine types and their sizes are in [`gpu_machines.csv`](gpu_machines.csv), because no price list has all of them: Azure returns no sizes, and Google Cloud calls both sizes of the A100 the same. The command stops when a price list has another number of vCPUs or GPUs, or more or less memory, than the CSV file, and when a price is zero. AWS lists capacity blocks at 0 USD; they are not on-demand prices and are skipped.

Left out:

- machine types with a part of a GPU (`g6f`, `gr6f`, small `g4-standard` and `NVads_A10_v5` sizes), because a node looks as if it had a whole one
- machine types with Arm CPUs (`g5g`, GB200, GB300), because images often don't run on both
- GPUs and accelerators of other vendors, and AWS `g3`, `p2` and older
- GPUs attached to Google Cloud `n1` machines, which have a price of their own
- Google Cloud `a2` and `a3` outside `us-central1`: the page only has Flex-start, spot and commitment prices for them there

To add a machine type, add a line to `gpu_machines.csv`. A new GPU model also needs an entry in [`internal/gpu/models.json`](../../internal/gpu/models.json), with the figures of its data sheet.
