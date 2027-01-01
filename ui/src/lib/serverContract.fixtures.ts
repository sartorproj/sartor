/**
 * Responses of the Sartor server, for contract tests. The examples are copied
 * from the server's docs/api-reference.md; the others are what its handlers
 * write for the cases the docs describe in prose (internal/server/api).
 */

/** GET /api/v1/tailorings/apps/example-api/explanation, "Recommendation Explanation" example. */
export const EXPLANATION_RESPONSE = {
  "success": true,
  "data": {
    "namespace": "apps",
    "name": "example-api",
    "analyzedAt": "2026-01-05T10:00:00Z",
    "analysisWindow": "168h0m0s",
    "strategy": "percentile",
    "containers": [
      {
        "name": "app",
        "cpu": {
          "request": {
            "value": "100m",
            "steps": [
              {
                "key": "totalMedian",
                "label": "Median over the analysis window of the cpu usage summed over all pods",
                "basis": "total",
                "output": {
                  "value": "780",
                  "unit": "millicores"
                }
              },
              {
                "key": "divideByReplicas",
                "label": "Divided by 20 typical replicas (the median replica count over the analysis window, within the bounds of HorizontalPodAutoscaler example-api)",
                "basis": "averagePerPod",
                "inputs": [
                  {
                    "name": "total",
                    "value": "780",
                    "unit": "millicores"
                  },
                  {
                    "name": "typicalReplicas",
                    "value": "20",
                    "unit": "replicas"
                  }
                ],
                "output": {
                  "value": "39",
                  "unit": "millicores"
                }
              },
              {
                "key": "divideByTargetUtilization",
                "label": "Divided by the 60% cpu Utilization target of HorizontalPodAutoscaler example-api",
                "basis": "averagePerPod",
                "inputs": [
                  {
                    "name": "usage",
                    "value": "39",
                    "unit": "millicores"
                  },
                  {
                    "name": "targetUtilization",
                    "value": "60",
                    "unit": "percent"
                  }
                ],
                "output": {
                  "value": "65",
                  "unit": "millicores"
                }
              },
              {
                "key": "minCPU",
                "label": "Raised to the MinCPU safety rail",
                "basis": "rule",
                "inputs": [
                  {
                    "name": "value",
                    "value": "65",
                    "unit": "millicores"
                  },
                  {
                    "name": "rail",
                    "value": "100",
                    "unit": "millicores"
                  }
                ],
                "output": {
                  "value": "100",
                  "unit": "millicores"
                }
              }
            ]
          },
          "limit": {
            "value": "123m",
            "steps": [
              {
                "key": "p99",
                "label": "P99 CPU usage of the busiest pod over the analysis window",
                "basis": "busiestPod",
                "output": {
                  "value": "95",
                  "unit": "millicores"
                }
              },
              {
                "key": "limitsBuffer",
                "label": "Added the 30% limits buffer",
                "basis": "busiestPod",
                "inputs": [
                  {
                    "name": "usage",
                    "value": "95",
                    "unit": "millicores"
                  },
                  {
                    "name": "buffer",
                    "value": "30",
                    "unit": "percent"
                  }
                ],
                "output": {
                  "value": "123",
                  "unit": "millicores"
                }
              }
            ]
          },
          "reason": "Sized so the 60% cpu Utilization target of HorizontalPodAutoscaler example-api matches the typical per-pod usage (39m, median of the summed usage per replica) at 20 replicas."
        },
        "memory": {
          "request": {
            "value": "480Mi",
            "steps": [
              {
                "key": "p95",
                "label": "P95 memory working set of the busiest pod over the analysis window",
                "basis": "busiestPod",
                "output": {
                  "value": "419430400",
                  "unit": "bytes"
                }
              },
              {
                "key": "requestsBuffer",
                "label": "Added the 20% requests buffer",
                "basis": "busiestPod",
                "inputs": [
                  {
                    "name": "usage",
                    "value": "419430400",
                    "unit": "bytes"
                  },
                  {
                    "name": "buffer",
                    "value": "20",
                    "unit": "percent"
                  }
                ],
                "output": {
                  "value": "503316480",
                  "unit": "bytes"
                }
              }
            ]
          },
          "limit": {
            "value": "559Mi",
            "steps": [
              {
                "key": "p99",
                "label": "P99 memory working set of the busiest pod over the analysis window",
                "basis": "busiestPod",
                "output": {
                  "value": "450887680",
                  "unit": "bytes"
                }
              },
              {
                "key": "limitsBuffer",
                "label": "Added the 30% limits buffer",
                "basis": "busiestPod",
                "inputs": [
                  {
                    "name": "usage",
                    "value": "450887680",
                    "unit": "bytes"
                  },
                  {
                    "name": "buffer",
                    "value": "30",
                    "unit": "percent"
                  }
                ],
                "output": {
                  "value": "586153984",
                  "unit": "bytes"
                }
              }
            ]
          },
          "reason": "HorizontalPodAutoscaler example-api does not scale on memory Utilization: sized per pod."
        },
        "guards": [
          {
            "guard": "Autoscaler",
            "resource": "cpu",
            "clamped": false,
            "message": "With the recommended cpu request 100m, the estimated cpu utilization is 39% against the 60% target of HorizontalPodAutoscaler/example-api; at 20 typical replicas it is estimated to settle at 13."
          },
          {
            "guard": "PeakPodMemory",
            "resource": "memory",
            "clamped": false,
            "message": "The memory request 480Mi covers the P95 working set of the busiest pod (400Mi)."
          },
          {
            "guard": "ObservedPeak",
            "resource": "memory",
            "clamped": true,
            "message": "The memory limit was raised from 480Mi to 559Mi, the strategy's memory limit (P99 working set of the busiest pod plus the limits buffer, within the change rails)."
          },
          {
            "guard": "RuntimeMemoryCap",
            "resource": "memory",
            "clamped": false,
            "message": "The memory limit 559Mi leaves room for --max-old-space-size=384 (env NODE_OPTIONS): it needs at least 480Mi."
          }
        ],
        "warnings": [
          "CPU throttling was not detected due to lack of signal: the metrics source has no usable throttling counters for this container. If its cpu limit throttles it, the measured cpu usage is too low and so is the recommendation."
        ]
      }
    ],
    "policy": {
      "memoryLimit": "limit-equals-request",
      "cpuLimit": "limit-ratio",
      "cpuLimitRatio": "1.23",
      "memoryRequestPercentile": 95,
      "runtimeMemoryCap": "enabled",
      "source": "default"
    },
    "autoscalingFit": {
      "rule": "hpaCPUWithSteadyMemory",
      "cpu": {
        "currentController": {
          "kind": "hpa",
          "name": "example-api",
          "metric": "cpu Utilization",
          "targetUtilization": 60
        },
        "suggestedController": {
          "kind": "hpa",
          "name": "example-api",
          "metric": "cpu Utilization",
          "targetUtilization": 60
        },
        "change": false,
        "reason": "Keep HPA example-api scaling on cpu Utilization; a VPA must not also control cpu, because it would change the requests the HPA utilization is relative to.",
        "evidence": {
          "peakToBaseline": "2.11",
          "container": "app",
          "spikeThreshold": "2.00",
          "steady": false
        }
      },
      "memory": {
        "currentController": {
          "kind": "none"
        },
        "suggestedController": {
          "kind": "vpa",
          "controlledResources": [
            "memory"
          ]
        },
        "change": true,
        "reason": "Memory has no autoscaler and is steady (P99/P50 1.13, spiky from 2.00): a VPA with controlledResources [memory] can size the memory requests alongside HPA example-api, which keeps scaling on cpu.",
        "evidence": {
          "peakToBaseline": "1.13",
          "container": "app",
          "spikeThreshold": "2.00",
          "steady": true
        }
      }
    }
  }
};

/** status.lastAnalysis.explanation of the same Tailoring: the RecommendationExplanation the endpoint reads. */
export const EMBEDDED_EXPLANATION = {
  "strategy": "percentile",
  "containers": [
    {
      "name": "app",
      "cpu": {
        "request": {
          "value": "100m",
          "steps": [
            {
              "key": "totalMedian",
              "label": "Median over the analysis window of the cpu usage summed over all pods",
              "basis": "total",
              "output": {
                "value": "780",
                "unit": "millicores"
              }
            },
            {
              "key": "divideByReplicas",
              "label": "Divided by 20 typical replicas (the median replica count over the analysis window, within the bounds of HorizontalPodAutoscaler example-api)",
              "basis": "averagePerPod",
              "inputs": [
                {
                  "name": "total",
                  "value": "780",
                  "unit": "millicores"
                },
                {
                  "name": "typicalReplicas",
                  "value": "20",
                  "unit": "replicas"
                }
              ],
              "output": {
                "value": "39",
                "unit": "millicores"
              }
            },
            {
              "key": "divideByTargetUtilization",
              "label": "Divided by the 60% cpu Utilization target of HorizontalPodAutoscaler example-api",
              "basis": "averagePerPod",
              "inputs": [
                {
                  "name": "usage",
                  "value": "39",
                  "unit": "millicores"
                },
                {
                  "name": "targetUtilization",
                  "value": "60",
                  "unit": "percent"
                }
              ],
              "output": {
                "value": "65",
                "unit": "millicores"
              }
            },
            {
              "key": "minCPU",
              "label": "Raised to the MinCPU safety rail",
              "basis": "rule",
              "inputs": [
                {
                  "name": "value",
                  "value": "65",
                  "unit": "millicores"
                },
                {
                  "name": "rail",
                  "value": "100",
                  "unit": "millicores"
                }
              ],
              "output": {
                "value": "100",
                "unit": "millicores"
              }
            }
          ]
        },
        "limit": {
          "value": "123m",
          "steps": [
            {
              "key": "p99",
              "label": "P99 CPU usage of the busiest pod over the analysis window",
              "basis": "busiestPod",
              "output": {
                "value": "95",
                "unit": "millicores"
              }
            },
            {
              "key": "limitsBuffer",
              "label": "Added the 30% limits buffer",
              "basis": "busiestPod",
              "inputs": [
                {
                  "name": "usage",
                  "value": "95",
                  "unit": "millicores"
                },
                {
                  "name": "buffer",
                  "value": "30",
                  "unit": "percent"
                }
              ],
              "output": {
                "value": "123",
                "unit": "millicores"
              }
            }
          ]
        },
        "reason": "Sized so the 60% cpu Utilization target of HorizontalPodAutoscaler example-api matches the typical per-pod usage (39m, median of the summed usage per replica) at 20 replicas."
      },
      "memory": {
        "request": {
          "value": "480Mi",
          "steps": [
            {
              "key": "p95",
              "label": "P95 memory working set of the busiest pod over the analysis window",
              "basis": "busiestPod",
              "output": {
                "value": "419430400",
                "unit": "bytes"
              }
            },
            {
              "key": "requestsBuffer",
              "label": "Added the 20% requests buffer",
              "basis": "busiestPod",
              "inputs": [
                {
                  "name": "usage",
                  "value": "419430400",
                  "unit": "bytes"
                },
                {
                  "name": "buffer",
                  "value": "20",
                  "unit": "percent"
                }
              ],
              "output": {
                "value": "503316480",
                "unit": "bytes"
              }
            }
          ]
        },
        "limit": {
          "value": "559Mi",
          "steps": [
            {
              "key": "p99",
              "label": "P99 memory working set of the busiest pod over the analysis window",
              "basis": "busiestPod",
              "output": {
                "value": "450887680",
                "unit": "bytes"
              }
            },
            {
              "key": "limitsBuffer",
              "label": "Added the 30% limits buffer",
              "basis": "busiestPod",
              "inputs": [
                {
                  "name": "usage",
                  "value": "450887680",
                  "unit": "bytes"
                },
                {
                  "name": "buffer",
                  "value": "30",
                  "unit": "percent"
                }
              ],
              "output": {
                "value": "586153984",
                "unit": "bytes"
              }
            }
          ]
        },
        "reason": "HorizontalPodAutoscaler example-api does not scale on memory Utilization: sized per pod."
      },
      "guards": [
        {
          "guard": "Autoscaler",
          "resource": "cpu",
          "clamped": false,
          "message": "With the recommended cpu request 100m, the estimated cpu utilization is 39% against the 60% target of HorizontalPodAutoscaler/example-api; at 20 typical replicas it is estimated to settle at 13."
        },
        {
          "guard": "PeakPodMemory",
          "resource": "memory",
          "clamped": false,
          "message": "The memory request 480Mi covers the P95 working set of the busiest pod (400Mi)."
        },
        {
          "guard": "ObservedPeak",
          "resource": "memory",
          "clamped": true,
          "message": "The memory limit was raised from 480Mi to 559Mi, the strategy's memory limit (P99 working set of the busiest pod plus the limits buffer, within the change rails)."
        },
        {
          "guard": "RuntimeMemoryCap",
          "resource": "memory",
          "clamped": false,
          "message": "The memory limit 559Mi leaves room for --max-old-space-size=384 (env NODE_OPTIONS): it needs at least 480Mi."
        }
      ],
      "warnings": [
        "CPU throttling was not detected due to lack of signal: the metrics source has no usable throttling counters for this container. If its cpu limit throttles it, the measured cpu usage is too low and so is the recommendation."
      ]
    }
  ],
  "policy": {
    "memoryLimit": "limit-equals-request",
    "cpuLimit": "limit-ratio",
    "cpuLimitRatio": "1.23",
    "memoryRequestPercentile": 95,
    "runtimeMemoryCap": "enabled",
    "source": "default"
  },
  "autoscalingFit": {
    "rule": "hpaCPUWithSteadyMemory",
    "cpu": {
      "currentController": {
        "kind": "hpa",
        "name": "example-api",
        "metric": "cpu Utilization",
        "targetUtilization": 60
      },
      "suggestedController": {
        "kind": "hpa",
        "name": "example-api",
        "metric": "cpu Utilization",
        "targetUtilization": 60
      },
      "change": false,
      "reason": "Keep HPA example-api scaling on cpu Utilization; a VPA must not also control cpu, because it would change the requests the HPA utilization is relative to.",
      "evidence": {
        "peakToBaseline": "2.11",
        "container": "app",
        "spikeThreshold": "2.00",
        "steady": false
      }
    },
    "memory": {
      "currentController": {
        "kind": "none"
      },
      "suggestedController": {
        "kind": "vpa",
        "controlledResources": [
          "memory"
        ]
      },
      "change": true,
      "reason": "Memory has no autoscaler and is steady (P99/P50 1.13, spiky from 2.00): a VPA with controlledResources [memory] can size the memory requests alongside HPA example-api, which keeps scaling on cpu.",
      "evidence": {
        "peakToBaseline": "1.13",
        "container": "app",
        "spikeThreshold": "2.00",
        "steady": true
      }
    }
  }
};

/** A Tailoring that was not analysed yet. */
export const EXPLANATION_NOT_ANALYZED_RESPONSE = {
  success: true,
  data: { namespace: 'apps', name: 'example-api', containers: [], reason: 'The Tailoring has not been analyzed yet.' },
};

/** An analysis made before the explanation was recorded. */
export const EXPLANATION_NOT_RECORDED_RESPONSE = {
  success: true,
  data: {
    namespace: 'apps',
    name: 'example-api',
    analyzedAt: '2026-01-02T03:04:05Z',
    analysisWindow: '168h0m0s',
    containers: [],
    reason: 'The last analysis did not record an explanation; it is recorded from the next analysis on.',
  },
};

/**
 * A limit without a value, and an autoscalingFit with only a rule: Go writes
 * the zero values of the other fields.
 */
export const EXPLANATION_SPARSE_RESPONSE = {
  success: true,
  data: {
    namespace: 'apps',
    name: 'example-api',
    analyzedAt: '2026-01-02T03:04:05Z',
    analysisWindow: '168h0m0s',
    strategy: 'percentile',
    containers: [
      {
        name: 'app',
        cpu: {
          request: {
            value: '100m',
            steps: [{ key: 'totalMedian', label: 'Median CPU usage of all pods together', basis: 'total', output: { value: '780', unit: 'millicores' } }],
          },
          limit: { reason: 'No cpu usage was measured.' },
        },
        memory: { request: {}, limit: {} },
      },
    ],
    autoscalingFit: {
      rule: 'noChange',
      cpu: { currentController: { kind: '' }, suggestedController: { kind: '' }, change: false, reason: '', evidence: {} },
      memory: { currentController: { kind: '' }, suggestedController: { kind: '' }, change: false, reason: '', evidence: {} },
    },
  },
};

/** GET /api/v1/prometheus/metrics?aggregation=avg&include=podCount, "Container Usage Time Series" example. */
export const USAGE_SERIES_RESPONSE = { success: true, data: {
  "aggregation": "avg",
  "resourceType": "cpu",
  "unit": "cores",
  "rateWindow": "5m0s",
  "stepSeconds": 3024,
  "points": [
    {
      "timestamp": 1767606624,
      "value": 0.039
    },
    {
      "timestamp": 1767609648,
      "value": null
    }
  ],
  "podCount": [
    {
      "timestamp": 1767606624,
      "value": 20
    },
    {
      "timestamp": 1767609648,
      "value": 0
    }
  ]
} };

/** Memory without include=podCount: podCount is null and there is no rate window. */
export const USAGE_SERIES_MEMORY_RESPONSE = {
  success: true,
  data: {
    aggregation: 'max',
    resourceType: 'memory',
    unit: 'MiB',
    stepSeconds: 18,
    points: [{ timestamp: 1767606624, value: 412.5 }],
    podCount: null,
  },
};

/** No pod had samples in the window. */
export const USAGE_SERIES_NO_SAMPLES_RESPONSE = {
  success: true,
  data: {
    aggregation: 'avg',
    resourceType: 'cpu',
    unit: 'cores',
    rateWindow: '5m0s',
    stepSeconds: 18,
    points: [],
    podCount: [],
    reason: 'No cpu samples of container app of Deployment apps/example-api in the last 1h0m0s.',
  },
};

/** GET /api/v1/analytics/fleet, "Fleet Overview" example. */
export const FLEET_RESPONSE = {
  success: true,
  data: {
    scope: 'managed',
    workloads: 142,
    excluded: { notAnalyzed: 2, invalidTarget: 0 },
    window: '168h',
    step: '1h',
    supported: true,
    partial: false,
    dataFrom: '2026-12-21T14:00:00Z',
    timestamps: [1798455600, 1798459200, 1798462800],
    cpu: {
      requested: [120.5, 120.5, 98.25],
      limits: [240, 240, 196.5],
      usage: [38.2, 41.7, 39.9],
      recommended: [55, 55, 55],
      containersWithoutLimit: 12,
    },
    memory: {
      requested: [512, 512, 430],
      limits: [768, 768, 640],
      usage: [301.4, 305.9, null],
      recommended: [350, 350, 350],
      containersWithoutLimit: 0,
    },
    recommendedFrom: '2026-12-22T00:00:00Z',
    eventsFrom: '2026-12-20T09:12:00Z',
    events: [
      {
        time: '2026-12-28T12:40:00Z',
        type: 'merged',
        provider: 'github',
        number: 12,
        url: 'https://github.com/example/apps/pull/12',
        cluster: '',
        namespace: 'apps',
        tailoring: 'example-api',
        cpuCores: -22.25,
        memoryGiB: -82,
      },
    ],
    savings: {
      cpuCores: [0, 0, 22.25],
      memoryGiB: [0, 0, 82],
      costPerMonth: [0, 0, 894.49],
      basis: 'merged',
      pricing: {
        cpuPricePerCoreHour: 0.038955,
        memPricePerGiBHour: 0.004373,
        source: 'static',
        provider: 'aws',
        region: 'eu-west-1',
        currency: 'USD',
        asOf: '2026-12-28',
      },
    },
    errors: [{ resource: 'memory', series: 'usage', message: '...' }],
  },
};

/** The metrics source cannot total a fleet. */
export const FLEET_UNSUPPORTED_RESPONSE = {
  success: true,
  data: { scope: 'managed', workloads: 142, window: '168h', step: '1h', supported: false, partial: false, timestamps: [], events: [] },
};

/** status.profileRecommendation, "Profile Recommendation" example. */
export const PROFILE_RECOMMENDATION = {
  "pattern": "seasonal",
  "strategy": "dsp",
  "parameters": {"maxChangePercent": 50},
  "confidence": 92,
  "reason": "CPU usage of container app repeats daily (24h autocorrelation 0.87) and peaks at 3.1x its daily low, so a seasonal profile fits better than a flat percentile.",
  "evidence": [
    {"key": "history", "label": "Usage history", "value": "7.0 days"},
    {"key": "autocorrelation24h", "label": "24h autocorrelation of CPU usage of container app", "value": "0.87"},
    {"key": "dailySwingRatio", "label": "Daily high to low ratio of CPU usage of container app", "value": "3.1"}
  ],
  "matchesActive": false,
  "applied": false,
  "evaluatedAt": "2026-01-02T03:04:05Z"
};

/** status.provisioning and status.lastAnalysis.signals, "OOM Kills and Throttling" example. */
export const SAFETY_SIGNALS_STATUS = {
  "provisioning": "underProvisioned",
  "lastAnalysis": {
    "signals": [
      {"name": "app", "cpuThrottledPercent": 41, "oomKills": 2, "lastOOMKill": "2026-12-01T21:04:05Z", "restarts": 3},
      {"name": "sidecar", "cpuThrottledPercent": 0, "noCPULimit": true, "oomKills": 0, "restarts": 0}
    ]
  }
};

/** status.lastAnalysis.confidence, "Recommendation Confidence" example. */
export const RECOMMENDATION_CONFIDENCE = {
  "score": 32,
  "level": "low",
  "reasons": [
    {
      "code": "QuietWindow",
      "message": "Usage was lower than usual in the last 7 days: the P95 cpu usage of container app was 150m, but 300m over the last 30 days, which is more than the recommendation covers.",
      "impact": 50
    },
    {
      "code": "RecentRollout",
      "message": "The newest version was rolled out 2 days ago, so part of the usage in the last 7 days can be from an earlier version.",
      "impact": 18
    }
  ],
  "windows": [
    {
      "window": "168h0m0s",
      "dataFrom": "2026-12-01T03:04:05Z",
      "containers": [{"name": "app", "p95CPU": "150m", "p99CPU": "210m", "p95Memory": "300Mi", "p99Memory": "320Mi"}]
    },
    {
      "window": "720h0m0s",
      "dataFrom": "2026-11-08T03:04:05Z",
      "containers": [{"name": "app", "p95CPU": "300m", "p99CPU": "415m", "p95Memory": "310Mi", "p99Memory": "330Mi"}]
    }
  ]
};

/** status.changes, "Change Records" example. */
export const CHANGE_RECORDS = [
  {
    "provider": "github",
    "prNumber": 12,
    "prUrl": "https://github.com/example/platform/pull/12",
    "state": "merged",
    "createdAt": "2026-12-01T08:12:40Z",
    "mergedAt": "2026-12-01T10:00:00Z",
    "mergeCommitSHA": "6f1c2d9e8b7a4c3d2e1f0a9b8c7d6e5f4a3b2c1d",
    "rolledOutAt": "2026-12-01T14:12:00Z",
    "replicas": 3,
    "before": [{"name": "app", "requests": {"cpu": "1", "memory": "1Gi"}, "limits": {"memory": "2Gi"}}],
    "written": [{"name": "app", "requests": {"cpu": "500m", "memory": "768Mi"}, "limits": {"memory": "1Gi"}}],
    "baseline": [{"name": "app", "cpuThrottledPercent": 0, "noCPULimit": true, "oomKills": 0, "restarts": 0}],
    "baselineWindow": "168h0m0s",
    "verification": {
      "phase": "Verified",
      "observeUntil": "2026-12-04T14:12:00Z",
      "checkedAt": "2026-12-04T14:20:00Z",
      "message": "No OOM kills and no added cpu throttling in the 3 days after the rollout.",
      "after": [{"name": "app", "cpuThrottledPercent": 0, "noCPULimit": true, "oomKills": 0, "restarts": 0}]
    }
  }
];

/** GET /api/v1/analytics/verified-savings, "Verified Savings" example. */
export const VERIFIED_SAVINGS_RESPONSE = {
  "success": true,
  "data": {
    "totals": {"cpuCores": 1.5, "memoryGiB": 0.75, "cost": {"netPerMonth": 46.54}},
    "pricing": {"cpuPricePerCoreHour": 0.04, "memPricePerGiBHour": 0.005},
    "counts": {"awaitingRollout": 0, "observing": 1, "verified": 1, "regressed": 0, "inconclusive": 0},
    "changes": [
      {
        "cluster": "",
        "namespace": "apps",
        "tailoring": "example-web",
        "provider": "github",
        "prNumber": 14,
        "prUrl": "https://github.com/example/platform/pull/14",
        "phase": "Observing",
        "message": "The values are live. Watching for OOM kills and cpu throttling until 2026-12-07 08:00 UTC.",
        "mergedAt": "2026-12-04T07:10:00Z",
        "rolledOutAt": "2026-12-04T08:00:00Z",
        "observeUntil": "2026-12-07T08:00:00Z",
        "cpuCores": 2,
        "memoryGiB": 1
      },
      {
        "cluster": "",
        "namespace": "apps",
        "tailoring": "example-api",
        "provider": "github",
        "prNumber": 12,
        "prUrl": "https://github.com/example/platform/pull/12",
        "phase": "Verified",
        "message": "No OOM kills and no added cpu throttling in the 3 days after the rollout.",
        "mergedAt": "2026-12-01T10:00:00Z",
        "rolledOutAt": "2026-12-01T14:12:00Z",
        "observeUntil": "2026-12-04T14:12:00Z",
        "cpuCores": 1.5,
        "memoryGiB": 0.75
      }
    ]
  }
};

/** GET /api/v1/discovery/report: the fields of the "Discovery Report" example, with an answer of a real server. */
export const DISCOVERY_REPORT_RESPONSE = {
  "success": true,
  "data": {
    "schemaVersion": 1,
    "generatedAt": "2026-12-29T00:08:14Z",
    "cluster": "",
    "window": "168h",
    "comparisonWindow": "720h",
    "partial": false,
    "metricsSource": "Atelier default",
    "totals": {
      "workloads": 6,
      "analyzed": 4,
      "underProvisioned": 1,
      "protected": 1,
      "signalsUnknown": 1,
      "cpuCores": 1.706,
      "memoryGiB": 0.179949,
      "requestedCpuCores": 5.6,
      "requestedMemoryGiB": 7.375,
      "cost": {"reclaimablePerHour": 0.07835, "increasePerHour": 0.011106, "netPerHour": 0.067244, "reclaimablePerMonth": 57.19576, "increasePerMonth": 8.107531, "netPerMonth": 49.088229},
      "lowConfidence": {"workloads": 1, "cpuCores": 0.4, "memoryGiB": 1, "cost": {"reclaimablePerHour": 0.019955, "increasePerHour": 0, "netPerHour": 0.019955, "reclaimablePerMonth": 14.56715, "increasePerMonth": 0, "netPerMonth": 14.56715}}
    },
    "pricing": {"cpuPricePerCoreHour": 0.038955, "memPricePerGiBHour": 0.004373, "source": "static", "provider": "aws", "region": "eu-west-1", "currency": "USD", "asOf": "2026-12-28"},
    "workloads": [
      {
        "namespace": "apps",
        "kind": "Deployment",
        "name": "example-api",
        "replicas": 3,
        "containers": [{"name": "app", "current": {"requests": {"cpu": "1", "memory": "1Gi"}, "limits": {"memory": "2Gi"}}, "recommended": {"requests": {"cpu": "510m", "memory": "1Gi"}, "limits": {"memory": "1Gi"}}}, {"name": "proxy", "current": {"requests": {"cpu": "100m", "memory": "128Mi"}, "limits": {"cpu": "200m", "memory": "128Mi"}}, "recommended": {"requests": {"cpu": "50m", "memory": "71002517"}, "limits": {"memory": "71002517"}}}],
        "provisioning": "overProvisioned",
        "protected": false,
        "signals": [{"name": "app", "cpuThrottledPercent": 0, "noCPULimit": true, "oomKills": 0, "restarts": 0}, {"name": "proxy", "cpuThrottledPercent": 9, "oomKills": 0, "restarts": 0}],
        "confidence": {"score": 90, "level": "high", "reasons": [{"code": "ShortHistory", "message": "The usage of container app goes back only 8 days, so there is nothing before the analysis window to compare it with.", "impact": 10}]},
        "cpuCores": 1.62,
        "memoryGiB": 0.176621,
        "requestedCpuCores": 3.3,
        "requestedMemoryGiB": 3.375,
        "cost": {"reclaimablePerHour": 0.063879, "increasePerHour": 0, "netPerHour": 0.063879, "reclaimablePerMonth": 46.632009, "increasePerMonth": 0, "netPerMonth": 46.632009},
        "notes": ["Container proxy: The container was throttled in 9% of its cpu periods: its measured cpu usage is capped by the cpu limit, so the P95 is a lower bound of what it needs."]
      },
      {
        "namespace": "apps",
        "kind": "Deployment",
        "name": "example-reports",
        "replicas": 2,
        "containers": [{"name": "app", "current": {"requests": {"cpu": "400m", "memory": "1Gi"}, "limits": {"memory": "1Gi"}}, "recommended": {"requests": {"cpu": "200m", "memory": "512Mi"}, "limits": {"memory": "512Mi"}}}],
        "provisioning": "overProvisioned",
        "protected": false,
        "signals": [{"name": "app", "cpuThrottledPercent": 0, "noCPULimit": true, "oomKills": 0, "restarts": 0}],
        "confidence": {"score": 34, "level": "low", "reasons": [{"code": "QuietWindow", "message": "Usage was lower than usual in the last 7 days: the P95 cpu usage of container app was 160m, but 319m over the last 30 days, which is more than the recommendation covers.", "impact": 50}, {"code": "RecentRollout", "message": "The newest version was rolled out 2 days ago, so part of the usage in the last 7 days can be from an earlier version.", "impact": 16}]},
        "cpuCores": 0.4,
        "memoryGiB": 1,
        "requestedCpuCores": 0.8,
        "requestedMemoryGiB": 2,
        "cost": {"reclaimablePerHour": 0.019955, "increasePerHour": 0, "netPerHour": 0.019955, "reclaimablePerMonth": 14.56715, "increasePerMonth": 0, "netPerMonth": 14.56715},
        "notes": []
      },
      {
        "namespace": "data",
        "kind": "Deployment",
        "name": "example-legacy",
        "replicas": 2,
        "containers": [{"name": "legacy", "current": {"requests": {"cpu": "500m", "memory": "512Mi"}, "limits": {"cpu": "1", "memory": "512Mi"}}, "recommended": {"requests": {"cpu": "332m", "memory": "367202066"}, "limits": {"memory": "367202066"}}}],
        "provisioning": "overProvisioned",
        "reason": "SignalsUnavailable",
        "message": "No request or memory limit is too low for the measured usage, but the metrics don't tell whether legacy ran out of memory or was throttled.",
        "protected": false,
        "confidence": {"score": 70, "level": "medium", "reasons": [{"code": "MissingSignals", "message": "The metrics backend does not tell: cpu throttling, OOM kills.", "impact": 20}, {"code": "ShortHistory", "message": "The usage of container legacy goes back only 8 days, so there is nothing before the analysis window to compare it with.", "impact": 10}]},
        "cpuCores": 0.336,
        "memoryGiB": 0.316033,
        "requestedCpuCores": 1,
        "requestedMemoryGiB": 1,
        "cost": {"reclaimablePerHour": 0.014471, "increasePerHour": 0, "netPerHour": 0.014471, "reclaimablePerMonth": 10.563751, "increasePerMonth": 0, "netPerMonth": 10.563751},
        "notes": []
      },
      {
        "namespace": "apps",
        "kind": "Deployment",
        "name": "example-worker",
        "replicas": 2,
        "containers": [{"name": "worker", "current": {"requests": {"cpu": "250m", "memory": "512Mi"}, "limits": {"cpu": "500m", "memory": "512Mi"}}, "recommended": {"requests": {"cpu": "375m", "memory": "704752951"}, "limits": {"cpu": "750m", "memory": "704752951"}}}],
        "provisioning": "underProvisioned",
        "reason": "OOMKilled",
        "message": "Container worker was OOM-killed 2 times in the last 7 days (last at 2026-12-28 00:10 UTC). Container worker was throttled in 41% of its cpu periods in the last 7 days. Container worker needs a cpu request of 375m, it has 250m. Container worker needs a memory limit of 672.1Mi, it has 512Mi. Container worker needs a memory request of 672.1Mi, it has 512Mi.",
        "protected": true,
        "signals": [{"name": "worker", "cpuThrottledPercent": 41, "oomKills": 2, "lastOOMKill": "2026-12-28T00:10:00Z", "restarts": 2}],
        "confidence": {"score": 90, "level": "high", "reasons": [{"code": "ShortHistory", "message": "The usage of container worker goes back only 8 days, so there is nothing before the analysis window to compare it with.", "impact": 10}]},
        "cpuCores": -0.25,
        "memoryGiB": -0.312705,
        "requestedCpuCores": 0.5,
        "requestedMemoryGiB": 1,
        "cost": {"reclaimablePerHour": 0, "increasePerHour": 0.011106, "netPerHour": -0.011106, "reclaimablePerMonth": 0, "increasePerMonth": 8.107531, "netPerMonth": -8.107531},
        "notes": ["Container worker: The container was throttled in 41% of its cpu periods: its measured cpu usage is capped by the cpu limit, so the P95 is a lower bound of what it needs.", "Raise the CPU limit of container worker from 500m to 750m.", "Raise the memory limit of container worker from 512Mi to 672.1Mi."]
      }
    ],
    "skipped": [
      {"namespace": "apps", "kind": "Deployment", "name": "example-old", "reason": "scaledToZero"},
      {"namespace": "jobs", "kind": "Deployment", "name": "example-new", "reason": "noMetrics"}
    ]
  }
};

/**
 * The gpu block of the discovery report, as a real server sent it for three clusters: east with node labels, west without
 * them (estimated machine types) and edge without node data and GPU requests.
 */
export const GPU_REPORT = {
  "clusters": [
    {"name": "east", "machines": "labels", "warnings": []},
    {"name": "edge", "machines": "unknown", "warnings": [{"code": "noRequests", "message": "GPU requests are missing in kube-state-metrics. Only workloads with GPU metrics are listed, without savings."}, {"code": "noNodes", "message": "No savings are shown, only efficiency gains, because kube-state-metrics has no node or pod data. Sartor can't tell which nodes could go."}]},
    {"name": "west", "machines": "estimated", "warnings": [{"code": "noNodeLabels", "message": "The machine types are estimated from the GPU model, GPU count and CPUs, because kube-state-metrics doesn't export the node labels. To use the real ones, allow the node labels listed in docs/gpu.md with --metric-labels-allowlist."}]}
  ],
  "warnings": [],
  "savings": {"amounts": [{"currency": "USD", "perMonth": 5506.8791, "lowConfidencePerMonth": 987.6607999999997}], "nodesFreed": 2, "nodesSmaller": 1},
  "efficiency": {"gpuHoursPerMonth": 730, "gpus": 1, "lowConfidenceGPUHoursPerMonth": 0},
  "nodes": [
    {"cluster": "east", "name": "gpu-2", "nodePool": "gpu", "model": "NVIDIA A10G", "gpus": 4, "machine": "g5.12xlarge", "priceBasis": "machineType", "outcome": "smaller", "target": {"machine": "g5.2xlarge", "model": "A10G", "gpus": 1}, "targetCount": 1, "perMonth": 3634.4583, "currency": "USD", "blockedBy": [], "notes": []},
    {"cluster": "east", "name": "gpu-1", "nodePool": "gpu", "model": "NVIDIA A10G", "gpus": 1, "machine": "g5.2xlarge", "priceBasis": "machineType", "outcome": "freed", "perMonth": 987.6608, "currency": "USD", "blockedBy": [], "notes": []},
    {"cluster": "west", "name": "gpu-2", "model": "NVIDIA A10G", "gpus": 1, "machine": "g5.2xlarge", "priceBasis": "estimated", "outcome": "freed", "perMonth": 884.76, "currency": "USD", "blockedBy": [], "notes": []},
    {"cluster": "east", "name": "gpu-3", "nodePool": "gpu", "model": "NVIDIA A10G", "gpus": 4, "machine": "g5.12xlarge", "priceBasis": "machineType", "outcome": "stays", "blockedBy": [{"code": "stillNeeded", "message": "Other pods still need a GPU there, and no cheaper machine was found for them."}], "notes": []},
    {"cluster": "east", "name": "gpu-4", "nodePool": "gpu", "model": "NVIDIA A10G", "gpus": 4, "machine": "g5.12xlarge", "priceBasis": "machineType", "outcome": "stays", "blockedBy": [{"code": "stillNeeded", "message": "Other pods still need a GPU there, and no cheaper machine was found for them."}], "notes": []},
    {"cluster": "east", "name": "gpu-5", "nodePool": "gpu", "model": "NVIDIA A10G", "gpus": 1, "machine": "g5.2xlarge", "priceBasis": "machineType", "outcome": "stays", "blockedBy": [], "notes": []},
    {"cluster": "west", "name": "gpu-1", "model": "NVIDIA A10G", "gpus": 1, "machine": "g5.2xlarge", "priceBasis": "estimated", "outcome": "stays", "blockedBy": [], "notes": []}
  ],
  "workloads": [
    {"cluster": "east", "namespace": "ml", "kind": "Deployment", "name": "embedder", "containers": ["app"], "resource": "nvidia.com/gpu", "gpusPerPod": 4, "pods": 1, "models": ["NVIDIA A10G"], "usage": {"models": ["NVIDIA A10G"], "engineMetric": true, "first": "2026-12-23T15:55:00Z", "coverage": 1, "gpuHours": 672, "busyShare": 0.125, "activityP99": 0.5, "memoryPeakBytes": 9437184000, "memoryTotalBytes": 25757220864, "usedPerPod": 1, "longerBusyShare": 0.125}, "recommendation": {"kind": "fewerGPUs", "message": "A pod never uses more than 1 of its 4 GPUs at the same time. Request 1.", "gpusPerPod": 1, "model": "a10g", "confidence": {"score": 79, "level": "medium", "reasons": [{"code": "Limited", "message": "Metrics can't show whether the application works with fewer GPUs.", "impact": 21}]}, "notes": []}, "nodes": ["gpu-2"], "together": [], "perMonth": 3634.4583, "currency": "USD", "gpuHoursPerMonth": 0},
    {"cluster": "east", "namespace": "ml", "kind": "StatefulSet", "name": "old-model", "containers": ["app"], "resource": "nvidia.com/gpu", "gpusPerPod": 1, "pods": 1, "models": ["NVIDIA A10G"], "usage": {"models": ["NVIDIA A10G"], "engineMetric": true, "first": "2026-12-23T15:55:00Z", "coverage": 1, "gpuHours": 168, "busyShare": 0, "activityP99": 0, "memoryPeakBytes": 18874368000, "memoryTotalBytes": 25757220864, "usedPerPod": 1, "longerBusyShare": 0}, "recommendation": {"kind": "idle", "message": "Its GPUs are busy 0% of the time. Remove the GPU request, or stop it.", "gpusPerPod": 0, "model": "a10g", "confidence": {"score": 100, "level": "high"}, "notes": ["A GPU that is kept ready on purpose looks the same as one that is not needed."]}, "nodes": ["gpu-1"], "together": [], "perMonth": 987.6608, "currency": "USD", "gpuHoursPerMonth": 0},
    {"cluster": "west", "namespace": "ml", "kind": "Deployment", "name": "demo", "containers": ["app"], "resource": "nvidia.com/gpu", "gpusPerPod": 1, "pods": 1, "models": ["NVIDIA A10G"], "usage": {"models": ["NVIDIA A10G"], "engineMetric": true, "first": "2026-12-23T15:55:00Z", "coverage": 1, "gpuHours": 168, "busyShare": 0, "activityP99": 0, "memoryPeakBytes": 12582912000, "memoryTotalBytes": 25757220864, "usedPerPod": 1, "longerBusyShare": 0}, "recommendation": {"kind": "idle", "message": "Its GPUs are busy 0% of the time. Remove the GPU request, or stop it.", "gpusPerPod": 0, "model": "a10g", "confidence": {"score": 100, "level": "high"}, "notes": ["A GPU that is kept ready on purpose looks the same as one that is not needed."]}, "nodes": ["gpu-2"], "together": [], "perMonth": 884.76, "currency": "USD", "gpuHoursPerMonth": 0},
    {"cluster": "east", "namespace": "ml", "kind": "Deployment", "name": "ranker", "containers": ["app"], "resource": "nvidia.com/gpu", "gpusPerPod": 2, "pods": 1, "models": ["NVIDIA A10G"], "usage": {"models": ["NVIDIA A10G"], "engineMetric": true, "first": "2026-12-23T15:55:00Z", "coverage": 1, "gpuHours": 336, "busyShare": 0.5, "activityP99": 0.6, "memoryPeakBytes": 15728640000, "memoryTotalBytes": 25757220864, "usedPerPod": 1, "longerBusyShare": 0.5}, "recommendation": {"kind": "fewerGPUs", "message": "A pod never uses more than 1 of its 2 GPUs at the same time. Request 1.", "gpusPerPod": 1, "model": "a10g", "confidence": {"score": 79, "level": "medium", "reasons": [{"code": "Limited", "message": "Metrics can't show whether the application works with fewer GPUs.", "impact": 21}]}, "notes": []}, "nodes": [], "together": [], "gpuHoursPerMonth": 730},
    {"cluster": "east", "namespace": "apps", "kind": "Deployment", "name": "notebook", "containers": ["app"], "resource": "nvidia.com/gpu", "gpusPerPod": 1, "pods": 2, "models": ["NVIDIA A10G"], "usage": {"models": ["NVIDIA A10G"], "engineMetric": true, "first": "2026-12-23T15:55:00Z", "coverage": 1, "gpuHours": 336, "busyShare": 0.5, "activityP99": 0.15, "memoryPeakBytes": 5242880000, "memoryTotalBytes": 25757220864, "usedPerPod": 1, "longerBusyShare": 0.5}, "recommendation": {"kind": "smallerGPU", "message": "Its memory and activity fit on a smaller GPU: T4.", "gpusPerPod": 1, "model": "t4", "confidence": {"score": 79, "level": "medium", "reasons": [{"code": "Limited", "message": "Metrics can't show how much longer requests take on a slower GPU.", "impact": 21}]}, "notes": ["Test it first: requests take longer on a slower GPU, which metrics can't predict."], "alternatives": [{"kind": "timeSlicing", "message": "2 of its pods fit on one GPU with time-slicing.", "gpusPerPod": 1, "model": "a10g", "podsPerGPU": 2, "confidence": {"score": 49, "level": "low", "reasons": [{"code": "Limited", "message": "Pods that share a GPU by time-slicing are not isolated from each other.", "impact": 51}]}, "notes": ["GPU memory is not isolated: one pod that uses too much can make the others fail. The setting changes every GPU of the node."]}]}, "nodes": [], "together": [], "gpuHoursPerMonth": 0},
    {"cluster": "edge", "namespace": "vision", "kind": "Deployment", "name": "detector", "containers": [], "gpusPerPod": 0, "pods": 1, "models": ["NVIDIA A30"], "usage": {"models": ["NVIDIA A30"], "engineMetric": true, "first": "2026-12-23T15:55:00Z", "coverage": 1, "gpuHours": 168, "busyShare": 0, "activityP99": 0, "memoryPeakBytes": 9437184000, "memoryTotalBytes": 25757220864, "usedPerPod": 1, "longerBusyShare": 0}, "recommendation": {"kind": "idle", "message": "Its GPUs are busy 0% of the time. Remove the GPU request, or stop it.", "gpusPerPod": 0, "model": "a30", "confidence": {"score": 100, "level": "high"}, "notes": ["A GPU that is kept ready on purpose looks the same as one that is not needed."]}, "nodes": [], "together": [], "gpuHoursPerMonth": 0},
    {"cluster": "east", "namespace": "apps", "kind": "Deployment", "name": "batch-server", "containers": ["app"], "resource": "nvidia.com/gpu", "gpusPerPod": 1, "pods": 1, "models": ["NVIDIA A10G"], "usage": {"models": ["NVIDIA A10G"], "engineMetric": true, "first": "2026-12-23T15:55:00Z", "coverage": 1, "gpuHours": 168, "busyShare": 0, "activityP99": 0, "memoryPeakBytes": 9437184000, "memoryTotalBytes": 25757220864, "usedPerPod": 1, "longerBusyShare": 0.6479166666666667}, "recommendation": {"kind": "idle", "message": "Its GPUs are busy 0% of the time. Remove the GPU request, or stop it.", "gpusPerPod": 0, "model": "a10g", "confidence": {"score": 45, "level": "low", "reasons": [{"code": "QuietWindow", "message": "The GPUs were busy 64.8% of the time in the longer window, and 0% in the analysis window.", "impact": 55}]}, "notes": ["A GPU that is kept ready on purpose looks the same as one that is not needed."]}, "nodes": ["gpu-5"], "together": [], "perMonth": 987.6608, "currency": "USD", "gpuHoursPerMonth": 0},
    {"cluster": "east", "namespace": "apps", "kind": "Deployment", "name": "search", "containers": ["app"], "resource": "nvidia.com/gpu", "gpusPerPod": 1, "pods": 2, "models": ["NVIDIA A10G"], "usage": {"models": ["NVIDIA A10G"], "engineMetric": true, "first": "2026-12-23T15:55:00Z", "coverage": 1, "gpuHours": 336, "busyShare": 1, "activityP99": 0.9, "memoryPeakBytes": 20971520000, "memoryTotalBytes": 25757220864, "usedPerPod": 1, "longerBusyShare": 1}, "recommendation": {"kind": "fits", "message": "No change is recommended.", "gpusPerPod": 1, "model": "a10g", "notes": ["Most GPU memory is in use. Frameworks such as vLLM and JAX reserve it at start, so the need may be lower; that can't be measured."]}, "nodes": [], "together": [], "gpuHoursPerMonth": 0},
    {"cluster": "east", "namespace": "ml", "kind": "Deployment", "name": "training", "containers": ["app"], "resource": "nvidia.com/gpu", "gpusPerPod": 2, "pods": 1, "models": ["NVIDIA A10G"], "usage": {"models": ["NVIDIA A10G"], "engineMetric": true, "first": "2026-12-23T15:55:00Z", "coverage": 1, "gpuHours": 336, "busyShare": 1, "activityP99": 0.95, "memoryPeakBytes": 22020096000, "memoryTotalBytes": 25757220864, "usedPerPod": 2, "longerBusyShare": 1}, "recommendation": {"kind": "fits", "message": "No change is recommended.", "gpusPerPod": 2, "model": "a10g", "notes": ["Most GPU memory is in use. Frameworks such as vLLM and JAX reserve it at start, so the need may be lower; that can't be measured."]}, "nodes": [], "together": [], "gpuHoursPerMonth": 0},
    {"cluster": "west", "namespace": "ml", "kind": "Deployment", "name": "chat", "containers": ["app"], "resource": "nvidia.com/gpu", "gpusPerPod": 1, "pods": 1, "models": ["NVIDIA A10G"], "usage": {"models": ["NVIDIA A10G"], "engineMetric": true, "first": "2026-12-23T15:55:00Z", "coverage": 1, "gpuHours": 168, "busyShare": 1, "activityP99": 0.9, "memoryPeakBytes": 20971520000, "memoryTotalBytes": 25757220864, "usedPerPod": 1, "longerBusyShare": 1}, "recommendation": {"kind": "fits", "message": "No change is recommended.", "gpusPerPod": 1, "model": "a10g", "notes": ["Most GPU memory is in use. Frameworks such as vLLM and JAX reserve it at start, so the need may be lower; that can't be measured."]}, "nodes": [], "together": [], "gpuHoursPerMonth": 0}
  ]
};

/** The same clusters without spec.pricing. */
export const GPU_REPORT_WITHOUT_PRICES = {
  "clusters": [
    {"name": "east", "machines": "labels", "warnings": []},
    {"name": "edge", "machines": "unknown", "warnings": [{"code": "noRequests", "message": "GPU requests are missing in kube-state-metrics. Only workloads with GPU metrics are listed, without savings."}, {"code": "noNodes", "message": "No savings are shown, only efficiency gains, because kube-state-metrics has no node or pod data. Sartor can't tell which nodes could go."}]},
    {"name": "west", "machines": "unknown", "warnings": []}
  ],
  "warnings": [{"code": "noPricing", "message": "There are no amounts, only GPU hours, because no prices are configured. Set spec.pricing in the Atelier."}],
  "savings": {"amounts": [], "nodesFreed": 2, "nodesSmaller": 0},
  "efficiency": {"gpuHoursPerMonth": 4380, "gpus": 6, "lowConfidenceGPUHoursPerMonth": 1460},
  "nodes": [
    {"cluster": "east", "name": "gpu-1", "nodePool": "gpu", "model": "NVIDIA A10G", "gpus": 1, "machine": "g5.2xlarge", "outcome": "freed", "blockedBy": [], "notes": []},
    {"cluster": "east", "name": "gpu-2", "nodePool": "gpu", "model": "NVIDIA A10G", "gpus": 4, "machine": "g5.12xlarge", "outcome": "stays", "blockedBy": [{"code": "stillNeeded", "message": "Other pods still need a GPU there, and no cheaper machine was found for them."}], "notes": []},
    {"cluster": "east", "name": "gpu-3", "nodePool": "gpu", "model": "NVIDIA A10G", "gpus": 4, "machine": "g5.12xlarge", "outcome": "stays", "blockedBy": [{"code": "stillNeeded", "message": "Other pods still need a GPU there, and no cheaper machine was found for them."}], "notes": []},
    {"cluster": "east", "name": "gpu-4", "nodePool": "gpu", "model": "NVIDIA A10G", "gpus": 4, "machine": "g5.12xlarge", "outcome": "stays", "blockedBy": [], "notes": []},
    {"cluster": "east", "name": "gpu-5", "nodePool": "gpu", "model": "NVIDIA A10G", "gpus": 1, "machine": "g5.2xlarge", "outcome": "stays", "blockedBy": [], "notes": []},
    {"cluster": "west", "name": "gpu-1", "model": "NVIDIA A10G", "gpus": 1, "outcome": "stays", "blockedBy": [], "notes": []},
    {"cluster": "west", "name": "gpu-2", "model": "NVIDIA A10G", "gpus": 1, "outcome": "freed", "blockedBy": [], "notes": []}
  ],
  "workloads": [
    {"cluster": "east", "namespace": "ml", "kind": "Deployment", "name": "embedder", "containers": ["app"], "resource": "nvidia.com/gpu", "gpusPerPod": 4, "pods": 1, "models": ["NVIDIA A10G"], "usage": {"models": ["NVIDIA A10G"], "engineMetric": true, "first": "2026-12-23T15:55:00Z", "coverage": 1, "gpuHours": 672, "busyShare": 0.125, "activityP99": 0.5, "memoryPeakBytes": 9437184000, "memoryTotalBytes": 25757220864, "usedPerPod": 1, "longerBusyShare": 0.125}, "recommendation": {"kind": "fewerGPUs", "message": "A pod never uses more than 1 of its 4 GPUs at the same time. Request 1.", "gpusPerPod": 1, "model": "a10g", "confidence": {"score": 79, "level": "medium", "reasons": [{"code": "Limited", "message": "Metrics can't show whether the application works with fewer GPUs.", "impact": 21}]}, "notes": []}, "nodes": [], "together": [], "gpuHoursPerMonth": 2190},
    {"cluster": "east", "namespace": "ml", "kind": "Deployment", "name": "ranker", "containers": ["app"], "resource": "nvidia.com/gpu", "gpusPerPod": 2, "pods": 1, "models": ["NVIDIA A10G"], "usage": {"models": ["NVIDIA A10G"], "engineMetric": true, "first": "2026-12-23T15:55:00Z", "coverage": 1, "gpuHours": 336, "busyShare": 0.5, "activityP99": 0.6, "memoryPeakBytes": 15728640000, "memoryTotalBytes": 25757220864, "usedPerPod": 1, "longerBusyShare": 0.5}, "recommendation": {"kind": "fewerGPUs", "message": "A pod never uses more than 1 of its 2 GPUs at the same time. Request 1.", "gpusPerPod": 1, "model": "a10g", "confidence": {"score": 79, "level": "medium", "reasons": [{"code": "Limited", "message": "Metrics can't show whether the application works with fewer GPUs.", "impact": 21}]}, "notes": []}, "nodes": [], "together": [], "gpuHoursPerMonth": 730},
    {"cluster": "east", "namespace": "ml", "kind": "StatefulSet", "name": "old-model", "containers": ["app"], "resource": "nvidia.com/gpu", "gpusPerPod": 1, "pods": 1, "models": ["NVIDIA A10G"], "usage": {"models": ["NVIDIA A10G"], "engineMetric": true, "first": "2026-12-23T15:55:00Z", "coverage": 1, "gpuHours": 168, "busyShare": 0, "activityP99": 0, "memoryPeakBytes": 18874368000, "memoryTotalBytes": 25757220864, "usedPerPod": 1, "longerBusyShare": 0}, "recommendation": {"kind": "idle", "message": "Its GPUs are busy 0% of the time. Remove the GPU request, or stop it.", "gpusPerPod": 0, "model": "a10g", "confidence": {"score": 100, "level": "high"}, "notes": ["A GPU that is kept ready on purpose looks the same as one that is not needed."]}, "nodes": [], "together": [], "gpuHoursPerMonth": 730},
    {"cluster": "west", "namespace": "ml", "kind": "Deployment", "name": "demo", "containers": ["app"], "resource": "nvidia.com/gpu", "gpusPerPod": 1, "pods": 1, "models": ["NVIDIA A10G"], "usage": {"models": ["NVIDIA A10G"], "engineMetric": true, "first": "2026-12-23T15:55:00Z", "coverage": 1, "gpuHours": 168, "busyShare": 0, "activityP99": 0, "memoryPeakBytes": 12582912000, "memoryTotalBytes": 25757220864, "usedPerPod": 1, "longerBusyShare": 0}, "recommendation": {"kind": "idle", "message": "Its GPUs are busy 0% of the time. Remove the GPU request, or stop it.", "gpusPerPod": 0, "model": "a10g", "confidence": {"score": 100, "level": "high"}, "notes": ["A GPU that is kept ready on purpose looks the same as one that is not needed."]}, "nodes": [], "together": [], "gpuHoursPerMonth": 730},
    {"cluster": "edge", "namespace": "vision", "kind": "Deployment", "name": "detector", "containers": [], "gpusPerPod": 0, "pods": 1, "models": ["NVIDIA A30"], "usage": {"models": ["NVIDIA A30"], "engineMetric": true, "first": "2026-12-23T15:55:00Z", "coverage": 1, "gpuHours": 168, "busyShare": 0, "activityP99": 0, "memoryPeakBytes": 9437184000, "memoryTotalBytes": 25757220864, "usedPerPod": 1, "longerBusyShare": 0}, "recommendation": {"kind": "idle", "message": "Its GPUs are busy 0% of the time. Remove the GPU request, or stop it.", "gpusPerPod": 0, "model": "a30", "confidence": {"score": 100, "level": "high"}, "notes": ["A GPU that is kept ready on purpose looks the same as one that is not needed."]}, "nodes": [], "together": [], "gpuHoursPerMonth": 0},
    {"cluster": "east", "namespace": "apps", "kind": "Deployment", "name": "batch-server", "containers": ["app"], "resource": "nvidia.com/gpu", "gpusPerPod": 1, "pods": 1, "models": ["NVIDIA A10G"], "usage": {"models": ["NVIDIA A10G"], "engineMetric": true, "first": "2026-12-23T15:55:00Z", "coverage": 1, "gpuHours": 168, "busyShare": 0, "activityP99": 0, "memoryPeakBytes": 9437184000, "memoryTotalBytes": 25757220864, "usedPerPod": 1, "longerBusyShare": 0.6479166666666667}, "recommendation": {"kind": "idle", "message": "Its GPUs are busy 0% of the time. Remove the GPU request, or stop it.", "gpusPerPod": 0, "model": "a10g", "confidence": {"score": 45, "level": "low", "reasons": [{"code": "QuietWindow", "message": "The GPUs were busy 64.8% of the time in the longer window, and 0% in the analysis window.", "impact": 55}]}, "notes": ["A GPU that is kept ready on purpose looks the same as one that is not needed."]}, "nodes": [], "together": [], "gpuHoursPerMonth": 730},
    {"cluster": "east", "namespace": "apps", "kind": "Deployment", "name": "notebook", "containers": ["app"], "resource": "nvidia.com/gpu", "gpusPerPod": 1, "pods": 2, "models": ["NVIDIA A10G"], "usage": {"models": ["NVIDIA A10G"], "engineMetric": true, "first": "2026-12-23T15:55:00Z", "coverage": 1, "gpuHours": 336, "busyShare": 0.5, "activityP99": 0.15, "memoryPeakBytes": 5242880000, "memoryTotalBytes": 25757220864, "usedPerPod": 1, "longerBusyShare": 0.5}, "recommendation": {"kind": "timeSlicing", "message": "2 of its pods fit on one GPU with time-slicing.", "gpusPerPod": 1, "model": "a10g", "podsPerGPU": 2, "confidence": {"score": 49, "level": "low", "reasons": [{"code": "Limited", "message": "Pods that share a GPU by time-slicing are not isolated from each other.", "impact": 51}]}, "notes": ["GPU memory is not isolated: one pod that uses too much can make the others fail. The setting changes every GPU of the node."]}, "nodes": [], "together": [], "gpuHoursPerMonth": 730},
    {"cluster": "east", "namespace": "apps", "kind": "Deployment", "name": "search", "containers": ["app"], "resource": "nvidia.com/gpu", "gpusPerPod": 1, "pods": 2, "models": ["NVIDIA A10G"], "usage": {"models": ["NVIDIA A10G"], "engineMetric": true, "first": "2026-12-23T15:55:00Z", "coverage": 1, "gpuHours": 336, "busyShare": 1, "activityP99": 0.9, "memoryPeakBytes": 20971520000, "memoryTotalBytes": 25757220864, "usedPerPod": 1, "longerBusyShare": 1}, "recommendation": {"kind": "fits", "message": "No change is recommended.", "gpusPerPod": 1, "model": "a10g", "notes": ["Most GPU memory is in use. Frameworks such as vLLM and JAX reserve it at start, so the need may be lower; that can't be measured.", "Smaller GPUs were not looked at, because the prices or the CPU and memory requests of its pods are not known."]}, "nodes": [], "together": [], "gpuHoursPerMonth": 0},
    {"cluster": "east", "namespace": "ml", "kind": "Deployment", "name": "training", "containers": ["app"], "resource": "nvidia.com/gpu", "gpusPerPod": 2, "pods": 1, "models": ["NVIDIA A10G"], "usage": {"models": ["NVIDIA A10G"], "engineMetric": true, "first": "2026-12-23T15:55:00Z", "coverage": 1, "gpuHours": 336, "busyShare": 1, "activityP99": 0.95, "memoryPeakBytes": 22020096000, "memoryTotalBytes": 25757220864, "usedPerPod": 2, "longerBusyShare": 1}, "recommendation": {"kind": "fits", "message": "No change is recommended.", "gpusPerPod": 2, "model": "a10g", "notes": ["Most GPU memory is in use. Frameworks such as vLLM and JAX reserve it at start, so the need may be lower; that can't be measured."]}, "nodes": [], "together": [], "gpuHoursPerMonth": 0},
    {"cluster": "west", "namespace": "ml", "kind": "Deployment", "name": "chat", "containers": ["app"], "resource": "nvidia.com/gpu", "gpusPerPod": 1, "pods": 1, "models": ["NVIDIA A10G"], "usage": {"models": ["NVIDIA A10G"], "engineMetric": true, "first": "2026-12-23T15:55:00Z", "coverage": 1, "gpuHours": 168, "busyShare": 1, "activityP99": 0.9, "memoryPeakBytes": 20971520000, "memoryTotalBytes": 25757220864, "usedPerPod": 1, "longerBusyShare": 1}, "recommendation": {"kind": "fits", "message": "No change is recommended.", "gpusPerPod": 1, "model": "a10g", "notes": ["Most GPU memory is in use. Frameworks such as vLLM and JAX reserve it at start, so the need may be lower; that can't be measured.", "Smaller GPUs were not looked at, because the prices or the CPU and memory requests of its pods are not known."]}, "nodes": [], "together": [], "gpuHoursPerMonth": 0}
  ]
};

/** One cluster without node data and GPU requests. */
export const GPU_REPORT_PARTIAL = {
  "clusters": [
    {"name": "", "machines": "unknown", "warnings": [{"code": "noRequests", "message": "GPU requests are missing in kube-state-metrics. Only workloads with GPU metrics are listed, without savings."}, {"code": "noNodes", "message": "No savings are shown, only efficiency gains, because kube-state-metrics has no node or pod data. Sartor can't tell which nodes could go."}]}
  ],
  "warnings": [],
  "savings": {"amounts": [], "nodesFreed": 0, "nodesSmaller": 0},
  "efficiency": {"gpuHoursPerMonth": 0, "gpus": 0, "lowConfidenceGPUHoursPerMonth": 0},
  "nodes": [],
  "workloads": [
    {"namespace": "vision", "kind": "Deployment", "name": "detector", "containers": [], "gpusPerPod": 0, "pods": 1, "models": ["NVIDIA A30"], "usage": {"models": ["NVIDIA A30"], "engineMetric": true, "first": "2026-12-23T15:55:00Z", "coverage": 1, "gpuHours": 168, "busyShare": 0, "activityP99": 0, "memoryPeakBytes": 9437184000, "memoryTotalBytes": 25757220864, "usedPerPod": 1, "longerBusyShare": 0}, "recommendation": {"kind": "idle", "message": "Its GPUs are busy 0% of the time. Remove the GPU request, or stop it.", "gpusPerPod": 0, "model": "a30", "confidence": {"score": 100, "level": "high"}, "notes": ["A GPU that is kept ready on purpose looks the same as one that is not needed."]}, "nodes": [], "together": [], "gpuHoursPerMonth": 0}
  ]
};
