# AI-Assisted Contributions

We're glad you're here, and yes, that includes AI-assisted contributions. Used well, these tools are great. This document is about using them well.

## Start with intent, not code

Before you open your editor, tell us what you're planning. File an issue, comment on one that already exists, or start a discussion. A quick conversation up front lets a maintainer point you toward the right approach, flag work that's already underway, and save you from pouring hours into something that won't land. A large pull request that arrives with no prior context is hard to review and often has to start over, which is frustrating for everyone.

Pull requests from contributors outside Elastic must reference an issue where a maintainer has agreed to the approach, or an issue labeled `help wanted` or `good first issue`. A newly opened issue is not an invitation to submit a fix: many issues are filed by Elastic engineers who already plan to do the work themselves. Pull requests without prior agreement may be closed without review.

## Own what you submit

If an agent helped write your code, you're still the author. That means you can read the diff and explain why every line is there. Walk through the change, run it locally, and confirm it does what you expect. AI is a way to move faster on work you understand, not a shortcut around understanding it. When a reviewer asks "why this approach?", the answer should come from you.

## Keep it focused

The contributions that go smoothly tend to be small and self-contained. A bug fix with a clear cause. A doc that clears up a rough spot. A missing test. Pick something you can take from start to finish and validate on your own machine. Sweeping changes that touch a dozen unrelated areas are hard to reason about and rarely merge as-is.

## Talk to us like yourself

When you're discussing a PR or an issue, we want your thoughts, not a summary of what an AI thinks you should say. Even a short, uncertain reply moves things forward more than polished text you haven't read.

## Disclose your use of AI

Fill in the **Generative AI disclosure** section of the [pull request template](.github/PULL_REQUEST_TEMPLATE.md): say whether you used a generative AI tool and, if so, which one and how. Also add an `Assisted-By: <tool name>` trailer to your commit message for each AI tool used. Focus on the parts you're least sure of, such as behavior you couldn't verify yourself.

## The bar is the same for everyone

How a change was produced doesn't change what we expect of it. Every contribution is held to the same standard for clarity, scope, and fit with the project's conventions. Pull requests that show the author doesn't understand the change, that reach further than they need to, or that ignore how Beats does things will be closed. That's not about the tools you used. It's about the result.

Thanks for pitching in. We're happy to have you.
