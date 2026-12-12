// Routing strategies supported by the setup wizard and described on the Help page.
export const strategies = [
  {
    type: 'passthrough',
    name: 'Passthrough',
    summary: 'Every request goes to one model. No decision is made.',
    how: [
      'The route is simply a name for one model. Switchyard forwards each request to it, retrying on timeouts, rate limits and server errors.',
    ],
    models: 'One',
    extraCalls: 'None',
    latency: 'None added',
    goodFor: [
      'Giving coworkers a stable name for a model, so you can swap the model later without touching their tools',
      'Tracking one model’s usage on its own',
    ],
    avoidWhen: ['You want to save money on easy tasks: nothing is routed'],
    settings: [{ name: 'Model', explain: 'The model that answers every request.' }],
  },
  {
    type: 'random',
    name: 'Random',
    summary: 'Splits traffic between models by weight, without looking at the request.',
    how: [
      'For each request, Switchyard picks one of the route’s models at random, in proportion to the weights. Weights 3 and 7 mean about 30% and 70%.',
      'Each pick is independent, so short runs won’t match the split exactly.',
    ],
    models: 'Two or more',
    extraCalls: 'None',
    latency: 'None added',
    goodFor: ['A/B comparisons between models', 'Gradually moving traffic to a new model', 'Baselines for cost experiments'],
    avoidWhen: ['The request itself should decide the model: hard tasks can land on the weak model'],
    settings: [
      { name: 'Models and weights', explain: 'Relative shares; they don’t need to add up to anything. A weight of 0 disables a model.', start: 'Equal weights' },
    ],
  },
  {
    type: 'auto',
    name: 'Auto',
    summary: 'Switchyard’s recommended default: starts on the efficient model and moves to the capable one when the work gets hard.',
    how: [
      'Auto is a preset of the Stage router: efficient-first, confidence 0.5, no judge. Nothing extra is called to decide.',
      'It reads the tool results in the conversation (files read or edited, commands run, tests passing or failing) to estimate where an agent is in its work. Settled, mechanical steps stay on the efficient model; errors, repeated failures, spinning and exploration move to the capable one. After escalating it stays on the capable model for a couple of turns.',
      'A request with no tool history (a plain chat question) has nothing to read, so it goes to the efficient model.',
    ],
    models: 'Two: capable and efficient',
    extraCalls: 'None',
    latency: 'Negligible',
    goodFor: ['Coding agents (Claude Code, Codex, OpenCode…): the signals are tuned for them', 'Saving money with no judge to run or pay for'],
    avoidWhen: ['Plain chat without tools: every request goes to the efficient model, however hard'],
    settings: [
      { name: 'Capable model', explain: 'Used for exploration, error recovery and hard reasoning.' },
      { name: 'Efficient model', explain: 'Used for routine steps and whenever the signals aren’t sure.' },
    ],
  },
  {
    type: 'llm_classifier',
    name: 'Classifier (capability)',
    summary: 'A judge model reads the task and estimates whether the weak model can solve it.',
    how: [
      'Before answering, Switchyard asks the judge model for a verdict: the probability that the weak model completes the task (p_solve), and whether the task is inside or outside the weak model’s abilities.',
      'If p_solve is at or above the threshold, the weak model answers; otherwise the strong one does. Verdicts that are uncertain or unsupported raise the bar by the threshold step. A verdict the judge can’t produce goes to the strong model.',
      'If the judge call fails, the classifier can select a target using its fallback policy.',
    ],
    models: 'Three roles: strong, weak and a judge (the judge can be one of the other two)',
    extraCalls: 'One judge call per decision',
    latency: 'The judge’s response time on every decision: about 2–4 s with a fast judge, much more with a reasoning model',
    goodFor: ['Chat and single questions, where the request text says how hard the task is', 'Teams mixing easy and hard questions on one route'],
    avoidWhen: [
      'Coding agents with “every request”: the judge runs on each tool step. Use “each new user message” or Auto',
      'Your only judge candidate is a slow reasoning model',
    ],
    settings: [
      { name: 'Strong / weak model', explain: 'Hard tasks go to the strong model, easy ones to the weak model.' },
      { name: 'Judge model', explain: 'Decides; never answers. See “Choosing a judge”.' },
      {
        name: 'Threshold (0–1)',
        explain: 'Lowest estimated chance of success that still goes to the weak model. Higher sends more to the strong model. Judges differ: a lenient judge needs a higher threshold.',
        start: '0.5; around 0.7 with a lenient judge',
      },
      {
        name: 'Judge runs',
        explain: '“Every request” judges each call, tool steps included. “Each new user message” judges when the person writes and keeps the choice through the tool steps that follow. “Once per session” judges the first message only. The last two need the tool to send a session ID (Claude Code, Codex and OpenCode do).',
        start: 'Each new user message',
      },
    ],
  },
]

export const byType = Object.fromEntries(strategies.map((s) => [s.type, s]))

// What we learned about judges running real traffic, shown on the Help page and in the
// classifier's help.
export const judgeAdvice = [
  'Fast and not a reasoning model. The judge runs before the answer, so its time adds to every decision. A reasoning model as judge can think for minutes (we measured a Qwen judge still running after 3 minutes; GPT-6 Luna took 18 s on a hard prompt; Haiku and Ministral took 2–4 s).',
  'Able to return structured JSON. Switchyard asks the judge for a JSON verdict through the provider’s structured-output feature.',
  'Reliable. Failed judge calls can reduce routing accuracy. Test a new judge in the Playground before applying it to all routes.',
  'Calibrate the threshold per judge. Different judges rate the same task differently: with Ministral as judge, a hard Rust design question went to the weak model at threshold 0.4, while GPT-6 Luna sent it to the strong model.',
  'Cheap per decision, not just per token. Judge tokens show up as “Routing tokens” on the Usage page.',
  'For the Classifier (capability), TypeSafe’s Jev is built for this: it returns a calibrated probability instead of writing a verdict. In our tests it decided in about 0.1 s for under a thousand input tokens, and separated easy from hard tasks at any threshold from 0.4 to 0.7. Add it as the “TypeSafe Jev” provider; it can only be a judge.',
]
