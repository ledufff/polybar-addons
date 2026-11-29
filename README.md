# polybar-addons (fork)

This is a fork of [markusressel/polybar-addons](https://github.com/markusressel/polybar-addons)
that adds **ramp indicators** to the `disk` and `network` modules.

The rest of the repo — `battery`, `zfs`, build setup, templating — is unchanged
from upstream.

## What's new

Both `disk` and `network` now expose two extra template placeholders each, which
render a block-character ramp (`⠀ ▁ ▂ ▃ ▄ ▅ ▆ ▇ █`) representing the current throughput:

| Program   | Placeholder         | Tracks                     |
|-----------|---------------------|----------------------------|
| `disk`    | `%ramp_read%`       | disk read throughput       |
| `disk`    | `%ramp_write%`      | disk write throughput      |
| `network` | `%ramp_received%`   | incoming network traffic   |
| `network` | `%ramp_transmitted%`| outgoing network traffic   |


```shell
> disk "%ramp_read% %ramp_write%"
▃ █
```

Read and write (and received/transmitted) are **independent** — each has its
own scale, so a disk that reads fast but writes slowly, or an asymmetric
network link, still produces a meaningful ramp in both directions.

When the corresponding rate is exactly zero, the ramp renders a visually-empty
character (`⠀`, U+2800) instead of disappearing. This keeps the module width
stable — no layout jitter as traffic starts and stops. This is a personal preference; when there is no activity I prefer to have an empty space, others will prefer the minimum block-character '▁'


Using colors is the intended way of using it, entirely up to the user's mnemonics. 

<img width="190" height="27" alt="scrot" src="https://github.com/user-attachments/assets/b2b57585-9318-4c3a-8e02-b88a69d7cb6a" />

Notice: This was written mostly with AI, whoops! Filthy, I know. 

