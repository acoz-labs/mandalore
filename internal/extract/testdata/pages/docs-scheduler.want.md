# Configuring the scheduler
The scheduler decides when each widget job runs. It reads its settings from the [scheduler] section of the configuration file and applies them at start-up.
## Settings
Setting Default Meaning
workers 4 How many jobs run at once
interval 30s How often the queue is checked
retry_limit 3 Attempts before a job is marked failed
## An example
This configuration runs eight workers and checks the queue every ten seconds:
[scheduler]
workers = 8
interval = "10s"
retry_limit = 5
Note
Changing workers needs a restart; the other settings are reloaded when the file changes.
## Troubleshooting
If jobs pile up, raise workers before lowering interval. A shorter interval only helps when the queue is often empty.
