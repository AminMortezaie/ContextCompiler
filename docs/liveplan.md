# LivePlan for pi

LivePlan ([arXiv 2608.06701](https://arxiv.org/abs/2608.06701)) is a deterministic monitor over an agent's trajectory. It detects drift from the intended plan Localize, Patch, Validate. Only when a drift is detected does it ask an advisor model for one next step.

The monitor is `cc liveplan`. The pi adapter is `extensions/pi/liveplan.ts`.

```
pi --extension extensions/pi/liveplan.ts
```

`CC_BIN` selects the `cc` binary. The default is `/workspace/bin/cc-ecloop`.

## Drifts

| Drift | Blocking |
| --- | --- |
| Premature patching, skip patching, skip validation | yes |
| Action oscillation, thought oscillation | yes |
| Prolonged navigation, reproduction, patching, or validation | no |
| Repeated navigation action | no |

A blocking drift stops the proposed tool call and returns the guidance as the block reason. A non-blocking drift lets the call run and appends the guidance at the end of the turn. When pi is about to settle before patching or validation, the monitor continues the run once with guidance.

The advisor is consulted only on a drift, and at most once every 5 steps unless 5 drifts occur in between. The advisor model is `opencode-go/deepseek-v4.1-flash`. The paper's advisor was `openai/gpt-5.2-codex`.

State is stored in `<repo>/.git/cc-liveplan/`. Advisor usage is in `advisor.json` there.
