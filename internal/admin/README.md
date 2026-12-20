# Administration

The /admin dashboard and its settings forms require no login, including on LAN HTTP listeners.
Anyone able to reach this address can change settings and issue PARA client keys.
Restrict network access to the intended operators. PARA_ADMIN_KEY still controls /metrics;
-local-admin is retained for compatibility with the existing local metrics mode.

/v1 still requires a PARA Bearer client key. Those keys are distinct from provider
API keys and ChatGPT authentication. Codex client passthrough remains separate.

Provider credentials use the configured Groq, OpenRouter, Gemini and HOJ identities;
forms cannot select arbitrary environment names or endpoints. Save replaces the key,
delete stores an empty override (suppressing environment fallback), and reset removes
the override so the configured environment variable is used again. Every credential
change requires a server restart. Blank save is invalid. Inputs are always blank,
and neither saved nor effective secrets are displayed.

Credentials persist as plaintext in the existing operator SQLite database, with
file permissions restricted to 0600 when opened, including existing database files.
This is not encryption; protect the containing directory and backups. Existing
client keys, quotas, YAML settings and free-policy validation are preserved.
