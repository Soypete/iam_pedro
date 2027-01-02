# pedro-bots

Helm chart for Pedro's bots. On the pedro-ops cluster it is release `pedro` in
namespace `chatbot`, with `values-pedro-ops.yaml`.

## Twitch bot with kei-proxy

`twitchBot.kei.enabled=true` runs the Twitch image that contains kei-proxy. The
chart then sets every `KEI_RUNTIME_*` variable and refuses to render if
`twitchBot.env` or `twitchBot.secretEnv` sets one.

### Turn it on

1. Create the OpenBao role `pedro-twitch` with `scripts/kei/setup-openbao-roles.sh`
   in pedro-ops. It works only for namespace `chatbot`.
2. In one change, set `twitchBot.image.tag` to an image that contains kei-proxy
   and reads `KEI_RUNTIME_TOKEN_FILE` (built from iam_pedro#144 or later; #141
   alone is not enough), and `twitchBot.kei.enabled` to `true`. Neither works without the other. To go
   back, change both back together.

### Rotate the token

OpenBao writes the token to a file once, when the pod starts. After you rotate
it, restart the pod:

```bash
kubectl rollout restart deployment/pedro-twitch -n chatbot
```

### If the pod does not start

- The `vault-agent-init` container fails: OpenBao refused the role or the path
  `secret/apps/kei/pedro-twitch`.
- The bot logs `KEI_RUNTIME_TOKEN is not set`: the secret has no
  `kei_runtime_token` key, or the image was built before iam_pedro#144.
- The bot logs `cannot read KEI_RUNTIME_TOKEN_FILE`: the injector did not run.

### State volume

`twitchBot.kei.persistence` sets the storage class and size. The volume claim
`pedro-twitch-kei-state` is kept when you turn Kei off or uninstall the release;
delete it by hand.
