package memory

// RollBack lets external tests (the CLI's open, in internal/server's
// callers) roll a signet back to an older schema as the upgrade tests do.
var RollBack = rollBack
