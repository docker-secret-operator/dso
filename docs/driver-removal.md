# The Docker secret driver was removed

Earlier releases served `POST /SecretDriver.Get` on `/run/docker/plugins/dso.sock`. That endpoint did not implement Docker's secret-provider plugin protocol and could not establish which workload would receive a secret, so it is no longer part of DSO. This is a product-scope change, not a temporary refusal. A provider integration that implements Docker's protocol may be considered separately.

## What you will see

| Configuration | Result |
|---|---|
| Generated service unit passing `--driver-socket /run/docker/plugins/dso.sock` | The agent starts and warns that the flag has no effect. No socket is created. |
| `--driver-socket` with any other value | The agent refuses to start. |

## Migrating

Remove `--driver-socket` from your service configuration, and a stale `/run/docker/plugins/dso.sock` if one remains. Deliver secrets with Compose `dso://` and `dsofile://` references, agent rotation, or `docker dso inject`. Unit generation, installer and uninstaller still mention the old directory; they change in a later release.
