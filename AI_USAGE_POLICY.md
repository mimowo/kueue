# Using AI to contribute to Kueue

We encourage productive AI use in Kueue. This policy draws on the
[Kubernetes AI guidance][upstream].

You remain responsible for your work and the messages you post. Every change
requires human review and approval before it is merged.

## During design

AI can help draft issues and [KEPs][kep] or build a prototype to explore
alternatives. During KEP review, we encourage keeping the prototype in sync
with the evolving design. Use what you learn to challenge assumptions, refine
the design and explain the trade-offs.

## During implementation

AI can help write code and tests. For complex changes, avoid relying on a
single draft. Iterate with AI on small, well-defined subtasks. Check each
result, give feedback and test the full change before asking for review.

We encourage using AI to plan a series of small, independently reviewable
PRs. Outline the goal, dependencies and merge order up front. Maintainers may
ask you to split hard-to-review PRs.

AI can also draft PR descriptions and commit messages. Keep both concise and
verify that they explain what changed and why. Leave AI attribution out of
commits, including co-author, sign-off and `Assisted-by` lines.

## During review

**As an author**, explain your decisions and answer questions. AI-drafted
replies are welcome if you verify their claims and they reflect your
reasoning. [CodeRabbit][config] suggestions are advisory, but address them
with a change or a brief explanation if you disagree.

**As a reviewer**, you can use AI to understand a change, explore
alternatives, spot bugs, suggest cleanups or draft comments. Feel free to
share AI findings or observations in review comments, even if they are
tentative. Give `/lgtm` or `/approve` only when you understand the change
well enough to explain your decision.

## Disclosure

Disclose your own AI use. Use the PR description when AI helps with code,
tests, docs, the description or commit messages. Use the issue description
when AI helps write an issue. For reviews and replies, mention it in your
AI-assisted comments (once is enough). If you used AI only to understand a
change, no disclosure is needed. Naming the model is welcome but optional.

[upstream]: https://www.kubernetes.dev/docs/guide/contributing/#ai-guidance
[kep]: https://github.com/kubernetes-sigs/kueue/blob/main/keps/NNNN-template/README.md
[config]: https://github.com/kubernetes-sigs/kueue/blob/main/.coderabbit.yaml
