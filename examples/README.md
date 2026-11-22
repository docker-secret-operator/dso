# DSO Examples (V3.2)

Example configurations (not production-qualified; DSO has open qualification gates) for Docker Secret Operator across different cloud providers and use cases.

## 🚀 Quick Start

### Local Development (File Backend)
Use the `file` provider for local development without cloud credentials:

```bash
mkdir -p .secrets
# examples/dso-local.yaml reads the secret named "postgres-password"
echo '{"password":"dev-pass"}' > .secrets/postgres-password.json

dso config validate -c examples/dso-local.yaml
```

The example injects the secret as a file (`/run/secrets/pg_pass`), and file
injection requires a non-root `uid`/`gid` (the example uses `1000`). The
`file` provider reads `<name>` or `<name>.json` from `config.path`, and a
relative path resolves against the working directory of the DSO process.

### Cloud Provider Setup

Choose your cloud provider and follow the complete guide:

| Provider | Guide | Includes |
|----------|-------|----------|
| **AWS Secrets Manager** | [aws-compose/README.md](./aws-compose) | docker-compose.yaml, dso.yaml, setup steps |
| **Azure Key Vault** | [azure-compose/README.md](./azure-compose) | docker-compose.yaml, dso.yaml, setup steps |
| **HashiCorp Vault** | [hashicorp-vault/README.md](./hashicorp-vault) | docker-compose.yaml, dso.yaml, setup steps |
| **Huawei Cloud CSMS** | [huawei-compose/README.md](./huawei-compose) | docker-compose.yaml, dso.yaml, setup steps |

## 📖 Learning Path

1. **New to DSO?** Start with [Local Development](#local-development-file-backend) above
2. **Using Cloud?** Go to your cloud provider's directory above
3. **Need reference configs?** See [Configuration Guide](../docs/configuration.md)
4. **Full concepts?** Read [Concepts & Architecture](../docs/concepts.md)

## 📝 Configuration Files

Example configurations for different scenarios:

- `dso-local.yaml` — Local file-based backend (development)
- `dso-minimal.yaml` — Minimal working config template
- `dso.aws.yaml` — AWS production example (file injection, IAM roles)
- Cloud provider subdirectories — Complete working examples with docker-compose.yaml

---
For detailed configuration schema, see the [Configuration Reference](../docs/configuration.md).
