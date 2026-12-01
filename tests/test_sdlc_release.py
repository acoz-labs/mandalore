import contextlib
import importlib.machinery
import importlib.util
import json
import os
from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch

from test_sdlc_evidence import CI_LOG_REDACTED, CI_SCRATCH, CI_SESSION, CI_SLUG, ci_log

loader = importlib.machinery.SourceFileLoader("release", str(Path(__file__).resolve().parents[1] / "bin/sdlc-release"))
spec = importlib.util.spec_from_loader(loader.name, loader)
r = importlib.util.module_from_spec(spec)
loader.exec_module(r)

# Fixture home paths are joined at runtime so no literal machine path sits in this file
# and public-content scans need no exclusion for it.
HOME = "/" + "home"


class GateTests(unittest.TestCase):
    def setUp(self):
        self.sha = "a" * 40
        self.artifact = "sha256:" + "b" * 64
        self.config = {"acceptance": ["bin/accept"], "delivery_profile": "service"}
        self.impl = [{"number": 2, "head": "c" * 40, "merge": self.sha, "author": "Builder"}]
        self.candidate = {"repo": "o/r", "issue": 1, "sha": self.sha, "artifact": self.artifact,
                          "implementation": self.impl, "spec_sha256": r.e.sha256(b"Specification"),
                          "config_sha256": r.e.sha256(r.e.encoded(self.config))}

    def gate(self, actor="Reviewer", subject=None, candidate=None):
        with patch.object(r.e, "identity"), patch.object(r, "on_default_branch"), patch.object(r, "latest_candidate", return_value=candidate or self.candidate), \
             patch.object(r.e, "api", return_value=subject or {"state": "open", "body": "Specification"}), \
             patch.object(r, "remote_config", return_value=self.config), \
             patch.object(r, "implementation", return_value=self.impl), \
             patch.object(r.e, "trusted_receipt", return_value="https://evidence") as verify:
            result = r.gate("o/r", 1, self.sha, self.artifact, actor)
            self.assertEqual(verify.call_args.kwargs["candidate_sha256"], r.e.sha256(r.e.encoded(self.candidate)))
            return result

    def test_gate_binds_acceptance_to_nomination_and_implementation(self):
        self.assertEqual(self.gate()["candidate"], self.candidate)

    def test_changed_spec_closed_issue_wrong_artifact_and_self_promotion_fail(self):
        cases = [{"subject": {"state": "open", "body": "Changed"}},
                 {"subject": {"state": "closed", "body": "Specification"}},
                 {"candidate": dict(self.candidate, artifact="sha256:" + "d" * 64)},
                 {"actor": "Builder"}]
        for case in cases:
            with self.subTest(case=case), self.assertRaises(r.e.Failure):
                self.gate(**case)

    def test_unmerged_or_missing_implementation_is_rejected(self):
        with self.assertRaises(r.e.Failure):
            r.implementation("o/r", self.sha, [])
        with patch.object(r.e, "api", return_value={"merged": False}):
            with self.assertRaises(r.e.Failure):
                r.implementation("o/r", self.sha, [2])

    def test_merged_but_unreviewed_implementation_is_rejected(self):
        pr = {"merged": True, "base": {"repo": {"full_name": "o/r"}},
              "merge_commit_sha": self.sha, "head": {"sha": self.sha}, "user": {"login": "Builder"}}
        with patch.object(r.e, "api", side_effect=[pr, {"status": "identical"}]), patch.object(r.e, "pages", return_value=[]):
            with self.assertRaisesRegex(r.e.Failure, "approval"):
                r.implementation("o/r", self.sha, [2])

    def test_candidate_outside_default_branch_is_rejected(self):
        with patch.object(r.e, "api", side_effect=[{"default_branch": "main"}, {"status": "diverged"}]):
            with self.assertRaises(r.e.Failure):
                r.on_default_branch("o/r", self.sha)


    def test_transition_gate_binds_policy_and_nomination_to_receipt(self):
        provenance = {"number": 3, "head": "e" * 40, "merge": "d" * 40, "author": "PolicyBuilder"}
        candidate = dict(self.candidate, policy_sha="d" * 40, policy_review=provenance)
        with patch.object(r.e, "identity"), patch.object(r, "on_default_branch"), \
             patch.object(r, "latest_candidate", return_value=candidate), \
             patch.object(r.e, "api", return_value={"state": "open", "body": "Specification"}), \
             patch.object(r, "candidate_config", return_value=self.config) as policy, \
             patch.object(r, "reviewed_policy", return_value=provenance), \
             patch.object(r, "implementation", return_value=self.impl), \
             patch.object(r.e, "trusted_receipt", return_value="https://evidence") as verify:
            r.gate("o/r", 1, self.sha, self.artifact, "Reviewer")
            policy.assert_called_once_with("o/r", self.sha, self.artifact, "d" * 40)
            self.assertEqual(verify.call_args.kwargs["candidate_sha256"], r.e.sha256(r.e.encoded(candidate)))

    def test_changed_transition_policy_fails_before_receipt_lookup(self):
        with patch.object(r.e, "identity"), patch.object(r, "on_default_branch"), \
             patch.object(r, "latest_candidate", return_value=dict(self.candidate, policy_sha="d" * 40)), \
             patch.object(r.e, "api", return_value={"state": "open", "body": "Specification"}), \
             patch.object(r, "candidate_config", return_value=dict(self.config, validation=["changed"])), \
             patch.object(r, "reviewed_policy", return_value=None), \
             patch.object(r.e, "trusted_receipt") as verify, self.assertRaisesRegex(r.e.Failure, "configuration changed"):
            r.gate("o/r", 1, self.sha, self.artifact, "Reviewer")
        verify.assert_not_called()


class PolicyRevisionTests(unittest.TestCase):
    def setUp(self):
        self.sha, self.policy_sha = "a" * 40, "c" * 40
        self.artifact = "sha256:" + "b" * 64
        self.policy = {"validation": ["bin/check"], "retained_candidates": [
            {"sha": self.sha, "artifact": self.artifact, "validation": ["bin/ci"],
             "reason": "Pre-adoption source full suite"}]}

    def test_normal_candidate_keeps_source_policy(self):
        with patch.object(r, "remote_config", return_value=self.policy) as config:
            self.assertEqual(r.candidate_config("o/r", self.sha, self.artifact), self.policy)
            config.assert_called_once_with("o/r", self.sha)

    def test_transition_checks_default_ancestry_and_missing_original_config(self):
        with patch.object(r, "on_default_branch") as branch, \
             patch.object(r, "reviewed_policy") as reviewed, \
             patch.object(r, "source_has_config", return_value=False), \
             patch.object(r.e, "api", return_value={"status": "ahead"}), \
             patch.object(r, "remote_config", return_value=self.policy):
            config = r.candidate_config("o/r", self.sha, self.artifact, self.policy_sha)
            self.assertEqual(config["validation"], ["bin/ci"])
            branch.assert_called_once_with("o/r", self.policy_sha)
            reviewed.assert_called_once_with("o/r", self.policy_sha)

    def test_configured_source_or_non_descendant_policy_refused(self):
        for exists, status in [(True, "ahead"), (False, "diverged"), (False, "behind")]:
            with self.subTest(exists=exists, status=status), patch.object(r, "on_default_branch"), \
                 patch.object(r, "source_has_config", return_value=exists), \
                 patch.object(r.e, "api", return_value={"status": status}), \
                 patch.object(r, "remote_config", return_value=self.policy), self.assertRaises(r.e.Failure):
                r.candidate_config("o/r", self.sha, self.artifact, self.policy_sha)

    def test_symbolic_or_equal_policy_refused(self):
        for policy in ["main", self.sha]:
            with self.subTest(policy=policy), self.assertRaises(r.e.Failure):
                r.candidate_config("o/r", self.sha, self.artifact, policy)

    def test_source_tree_check_does_not_treat_truncation_as_absence(self):
        with patch.object(r.e, "api", return_value={"truncated": True, "tree": []}), self.assertRaises(r.e.Failure):
            r.source_has_config("o/r", self.sha)

    def test_unreviewed_direct_policy_push_is_refused(self):
        with patch.object(r.e, "api", return_value={"commit": {"tree": {"sha": "tree"}}}), \
             patch.object(r.e, "pages", return_value=[]), self.assertRaisesRegex(r.e.Failure, "independently reviewed"):
            r.reviewed_policy("o/r", self.policy_sha)

    def test_reviewed_policy_requires_exact_tree_and_independent_proof(self):
        pr = {"number": 3, "merged": True, "draft": False, "merge_commit_sha": self.policy_sha,
              "base": {"repo": {"full_name": "o/r"}}, "head": {"sha": "d" * 40}, "user": {"login": "Builder"}}
        def api(endpoint):
            if "/commits/" in endpoint:
                return {"commit": {"tree": {"sha": "tree"}}}
            if endpoint.endswith("/pulls/3"):
                return pr
            if endpoint.endswith("/permission"):
                return {"permission": "write"}
            raise AssertionError(endpoint)
        def pages(endpoint):
            if endpoint.endswith("/pulls"):
                return [{"number": 3}]
            return [{"user": {"login": "Reviewer"}}]
        with patch.object(r.e, "api", side_effect=api), patch.object(r.e, "pages", side_effect=pages), \
             patch.object(r.review, "approval", return_value=["Reviewer"]), \
             patch.object(r, "remote_config", return_value=self.policy), \
             patch.object(r.e, "trusted_receipt") as receipt:
            r.reviewed_policy("o/r", self.policy_sha)
            self.assertEqual(receipt.call_args.kwargs["eligible"], ["Reviewer"])
            receipt.side_effect = r.e.Failure("Missing proof")
            with self.assertRaises(r.e.Failure):
                r.reviewed_policy("o/r", self.policy_sha)


class PromotionTests(unittest.TestCase):
    def test_transition_refuses_generic_promotion_before_execution(self):
        with patch.object(r, "gate", return_value={"candidate": {"policy_sha": "c" * 40}}), \
             patch.object(r.e, "clean_head") as inspect, self.assertRaisesRegex(r.e.Failure, "runbook"):
            r.release(Path("source"), "o/r", 1, "a" * 40, "sha256:" + "b" * 64,
                      "Reviewer", Path("output"))
        inspect.assert_not_called()

    def test_resume_verifies_without_repeating_promotion(self):
        with tempfile.TemporaryDirectory() as folder:
            root = Path(folder) / "repo"
            root.mkdir()
            output = Path(folder) / "receipt"
            output.mkdir()
            candidate = {"sha": "a" * 40, "artifact": "sha256:" + "b" * 64}
            config = {"promotion": ["echo promotion >> deployed"],
                      "release_verification": ["echo verified"], "rollback": ["echo restore"]}
            receipt = {"candidate": candidate, "state": "promotion", "commands": []}
            (output / "release.json").write_text(json.dumps(receipt))
            checked = {"candidate": candidate, "config": config, "acceptance": "https://evidence"}
            with patch.object(r, "gate", return_value=checked), \
                 patch.object(r.e, "clean_head", return_value="a" * 40), \
                 patch.object(r.e, "config_at", return_value=config):
                with self.assertRaises(r.e.Failure):
                    r.release(root, "o/r", 1, "a" * 40, candidate["artifact"], "Reviewer", output)
                result = r.release(root, "o/r", 1, "a" * 40, candidate["artifact"], "Reviewer", output, True)
            self.assertEqual(result["state"], "verified")
            self.assertFalse((root / "deployed").exists())
            self.assertEqual([c["phase"] for c in result["commands"]], ["release_verification"])

    def test_missing_promotion_capability_is_not_success(self):
        with tempfile.TemporaryDirectory() as folder:
            root = Path(folder) / "repo"
            root.mkdir()
            config = {"promotion": [], "release_verification": ["true"], "rollback": ["true"]}
            with patch.object(r, "gate", return_value={"candidate": {}, "config": config}), \
                 patch.object(r.e, "clean_head", return_value="a" * 40), patch.object(r.e, "config_at", return_value=config):
                with self.assertRaises(r.e.Failure):
                    r.release(root, "o/r", 1, "a" * 40, "sha256:" + "b" * 64, "Reviewer", Path(folder) / "output")


class FinalizeTests(unittest.TestCase):
    """Release logs get the same redaction and check-before-posting as evidence."""

    def setUp(self):
        self.temp = tempfile.TemporaryDirectory()
        self.addCleanup(self.temp.cleanup)
        self.folder = Path(self.temp.name)
        self.candidate = {"repo": "o/r", "issue": 1, "sha": "a" * 40, "artifact": "sha256:" + "b" * 64}
        self.config = {"release_verification": ["bin/verify"]}
        self.posts = []
        redactor = r.e.Redactor({f"{HOME}/synthuser"}, {"/private/tmp", "/tmp"}, {"synthuser"})
        stubs = [patch.object(r, "gate", return_value={"candidate": self.candidate, "config": self.config}),
                 patch.object(r.e, "local_redactor", return_value=redactor),
                 patch.object(r.e, "api", side_effect=self.api)]
        for stub in stubs:
            stub.start()
            self.addCleanup(stub.stop)

    def api(self, endpoint, payload):
        self.posts.append(payload["body"])
        return {"html_url": f"https://github.com/o/r/issues/1#issuecomment-{len(self.posts)}"}

    def finalize(self, log, summary="Release verified"):
        (self.folder / "command-1.log").write_bytes(log)
        receipt = {"candidate": self.candidate, "state": "verified",
                   "commands": [{"phase": "release_verification", "command": "bin/verify", "exit_code": 0,
                                 "log": "command-1.log", "sha256": r.e.sha256(log)}]}
        (self.folder / "release.json").write_text(json.dumps(receipt))
        with contextlib.redirect_stdout(None):
            r.finalize(self.folder / "release.json", "Reviewer", True, summary)
        return json.loads(self.posts[-1].split("\n```json\n", 1)[1].rsplit("\n```", 1)[0])

    def test_release_logs_are_redacted_with_both_hashes(self):
        log = f"deployed from {HOME}/synthuser/app via /tmp/synthuser-stage/x\n".encode()
        published = self.finalize(log)
        text = self.posts[0].split("\n\n", 1)[1]
        self.assertEqual(text, "deployed from ~/app via {tmp}/{user}-stage/x\n")
        self.assertEqual(published["redaction"], 2)
        self.assertEqual(published["logs"][0]["sha256"], r.e.sha256(text.encode()))
        self.assertEqual(published["logs"][0]["original_sha256"], r.e.sha256(log))

    def test_real_ci_log_scratch_folder_collapses_into_tmp(self):
        log = ci_log()
        published = self.finalize(log)
        text = self.posts[0].split("\n\n", 1)[1]
        self.assertEqual(text, CI_LOG_REDACTED)
        for value in ("claude-", CI_SLUG, CI_SESSION, "synthuser"):
            self.assertNotIn(value, "".join(self.posts))
        self.assertEqual(published["logs"][0]["sha256"], r.e.sha256(text.encode()))
        self.assertEqual(published["logs"][0]["original_sha256"], r.e.sha256(log))

    def test_nothing_to_redact_posts_the_log_unchanged(self):
        log = b"release verified; claude-501 ran in /srv/app\n"
        published = self.finalize(log)
        self.assertEqual(self.posts[0].split("\n\n", 1)[1].encode(), log)
        self.assertEqual(published["logs"][0]["sha256"], published["logs"][0]["original_sha256"])

    def test_scratch_folder_remainder_posts_nothing(self):
        with self.assertRaisesRegex(r.e.Failure, "Claude scratch"):
            self.finalize(f"x/tmp/{CI_SCRATCH}/a\n".encode())
        self.assertEqual(self.posts, [])

    def test_leftover_or_oversized_receipt_posts_nothing(self):
        for summary, message in [(f"see {HOME}/synthuser/notes", "summary"), ("x" * 60000, "too large")]:
            with self.subTest(message=message):
                with self.assertRaisesRegex(r.e.Failure, message):
                    self.finalize(b"ok\n", summary)
                self.assertEqual(self.posts, [])



SHA, ART, MAIN_HEAD = "a" * 40, "sha256:" + "b" * 64, "d" * 40
IMPL_HEAD, DECL, DECL_PARENT, DECL_HEAD, DECL_BASE = "c" * 40, "1" * 40, "2" * 40, "3" * 40, "4" * 40
DECL_MERGE_BASE, FIX, FIX_HEAD = "5" * 40, "6" * 40, "7" * 40
CANDIDATE_CONFIG = {"delivery_profile": "artifact", "acceptance": ["bin/accept"], "validation": ["bin/ci"]}
DECLARED = {"delivery_profile": "artifact", "validation": ["bin/ci"], "maintenance_branches": ["2.x"]}
UNDECLARED = {"delivery_profile": "artifact", "validation": ["bin/ci"]}


def contents(config):
    import base64
    return {"content": base64.b64encode(json.dumps(config).encode()).decode()}


def pr(number, head, base_ref="main", base_sha="e" * 40, author="Builder", merge=SHA):
    return {"number": number, "merged": True, "merged_at": "2026-12-01T00:00:00Z", "draft": False,
            "merge_commit_sha": merge, "head": {"sha": head}, "user": {"login": author},
            "base": {"repo": {"full_name": "o/r"}, "ref": base_ref, "sha": base_sha}}


def approved(head):
    return [{"id": 1, "state": "APPROVED", "user": {"login": "Reviewer"}, "commit_id": head,
             "submitted_at": "2026-12-01T00:00:00Z"}]


class FakeGitHub:
    """Answers exact endpoints only and records every call, so an extra call or a read at the wrong ref fails."""

    def __init__(self, routes):
        self.routes, self.calls, self.posts = routes, [], []

    def api(self, endpoint, payload=None):
        self.calls.append(endpoint)
        if payload is not None and endpoint != "graphql":
            self.posts.append(payload)
            return {"html_url": "https://github.com/o/r/issues/1#issuecomment-9"}
        if endpoint not in self.routes:
            raise AssertionError(f"Unexpected request {endpoint}")
        value = self.routes[endpoint]
        if isinstance(value, Exception):
            raise value
        return json.loads(json.dumps(value))


def default_routes():
    routes = {
        "user": {"login": "Reviewer"},
        "repos/o/r": {"default_branch": "main"},
        f"repos/o/r/compare/{SHA}...main": {"status": "ahead"},
        "repos/o/r/issues/1": {"state": "open", "body": "Specification"},
        f"repos/o/r/contents/.sdlc/config.json?ref={SHA}": contents(CANDIDATE_CONFIG),
        "repos/o/r/pulls/2": pr(2, IMPL_HEAD),
        f"repos/o/r/compare/{SHA}...{SHA}": {"status": "identical"},
        "repos/o/r/pulls/2/reviews?per_page=100&page=1": approved(IMPL_HEAD),
    }
    for login in ("Reviewer", "Builder", "Maintainer"):
        routes[f"repos/o/r/collaborators/{login}/permission"] = {"permission": "write"}
    return routes


def nomination_comment(candidate):
    return [{"id": 9, "user": {"login": "Reviewer"},
             "body": r.MARKER + "\n```json\n" + json.dumps(candidate, indent=2) + "\n```"}]


class DefaultBranchUnchangedTests(unittest.TestCase):
    """Calls, nomination and environment of a default-branch release, captured from main before this change."""

    def nominate(self, github, **kwargs):
        with tempfile.TemporaryDirectory() as folder, patch.object(r.e, "api", side_effect=github.api), \
             patch.object(r.review, "gh", side_effect=github.api), contextlib.redirect_stdout(None):
            return r.nominate("o/r", 1, SHA, ART, [2], "Reviewer", Path(folder) / "candidate.json", **kwargs)

    def gated(self, github, candidate):
        github.routes["repos/o/r/issues/1/comments?per_page=100&page=1"] = nomination_comment(candidate)
        return patch.multiple(r.e, api=github.api, trusted_receipt=lambda *a, **k: "https://evidence")

    def test_default_nomination_calls_and_record(self):
        github = FakeGitHub(default_routes())
        candidate = self.nominate(github)
        self.assertNotIn("branch", candidate)
        self.assertEqual(github.calls, DEFAULT_NOMINATE_CALLS)

    def test_default_gate_calls(self):
        github = FakeGitHub(default_routes())
        candidate = self.nominate(github)
        github.calls.clear()
        with self.gated(github, candidate), patch.object(r.review, "gh", side_effect=github.api):
            r.gate("o/r", 1, SHA, ART, "Reviewer")
        self.assertEqual(github.calls, DEFAULT_GATE_CALLS)

    def test_off_default_gate_keeps_its_message_and_order(self):
        github = FakeGitHub(default_routes())
        candidate = self.nominate(github)
        github.routes[f"repos/o/r/compare/{SHA}...main"] = {"status": "diverged"}
        malformed = [{"id": 9, "user": {"login": "Reviewer"}, "body": r.MARKER + "\n```json\n{bad\n```"}]
        for name, comments, calls in [("nominated", nomination_comment(candidate), OFF_DEFAULT_GATE_CALLS),
                                      ("missing", [], OFF_DEFAULT_GATE_CALLS[:-1]),
                                      ("malformed", malformed, OFF_DEFAULT_GATE_CALLS)]:
            with self.subTest(name):
                github.calls.clear()
                github.routes["repos/o/r/issues/1/comments?per_page=100&page=1"] = comments
                with patch.object(r.e, "api", side_effect=github.api), \
                     self.assertRaisesRegex(r.e.Failure, "^Release candidate must be on the default branch$"):
                    r.gate("o/r", 1, SHA, ART, "Reviewer")
                self.assertEqual(github.calls, calls)

    def test_default_promotion_environment_drops_a_leftover_maintenance_branch(self):
        github = FakeGitHub(default_routes())
        candidate = self.nominate(github)
        with tempfile.TemporaryDirectory() as folder:
            root = Path(folder) / "repo"
            root.mkdir()
            config = dict(CANDIDATE_CONFIG, promotion=['printf %s "${RELEASE_MAINTENANCE_BRANCH-unset}" > seen'],
                          release_verification=["true"], rollback=["true"])
            github.routes[f"repos/o/r/contents/.sdlc/config.json?ref={SHA}"] = contents(config)
            candidate = self.nominate(FakeGitHub(dict(github.routes)))
            github.calls.clear()
            with self.gated(github, candidate), patch.object(r.review, "gh", side_effect=github.api), \
                 patch.object(r.e, "clean_head", return_value=SHA), patch.object(r.e, "config_at", return_value=config), \
                 patch.dict(os.environ, {"RELEASE_MAINTENANCE_BRANCH": "2.x"}), contextlib.redirect_stdout(None):
                r.release(root, "o/r", 1, SHA, ART, "Reviewer", Path(folder) / "release")
            self.assertEqual((root / "seen").read_text(), "unset")
            self.assertEqual(github.calls, DEFAULT_GATE_CALLS)


# Captured by running these tests against main's bin/sdlc-release (b66fc35) before this change.
IDENTITY = ["user", "repos/o/r/collaborators/Reviewer/permission"]
ON_DEFAULT = ["repos/o/r", f"repos/o/r/compare/{SHA}...main"]
IMPLEMENTATION = ["repos/o/r/pulls/2", f"repos/o/r/compare/{SHA}...{SHA}",
                  "repos/o/r/pulls/2/reviews?per_page=100&page=1", "repos/o/r/collaborators/Reviewer/permission"]
NOMINATION_READ = ["repos/o/r/issues/1/comments?per_page=100&page=1", "repos/o/r/collaborators/Reviewer/permission"]
DEFAULT_NOMINATE_CALLS = IDENTITY + ON_DEFAULT + ["repos/o/r/issues/1", f"repos/o/r/contents/.sdlc/config.json?ref={SHA}"] \
    + IMPLEMENTATION + ["repos/o/r/issues/1/comments"]
DEFAULT_GATE_CALLS = IDENTITY + ON_DEFAULT + NOMINATION_READ + ["repos/o/r/issues/1",
                                                                f"repos/o/r/contents/.sdlc/config.json?ref={SHA}"] + IMPLEMENTATION
# On main a refused gate stopped after ON_DEFAULT; it now also reads the nomination, and nothing else.
OFF_DEFAULT_GATE_CALLS = IDENTITY + ON_DEFAULT + NOMINATION_READ


LATER, MERGE, REVOKE, SIDE, OLD_HEAD, PUSH = "8" * 40, "9" * 40, "0" * 40, "ab" * 20, "cd" * 20, "ef" * 20
HISTORY = f"repos/o/r/commits?sha={MAIN_HEAD}&per_page=100"


def has_config(routes, *shas):
    for sha in shas:
        routes[f"repos/o/r/git/trees/{sha}"] = {"tree": [{"path": ".sdlc", "type": "tree", "sha": "policy-tree"}]}
    routes["repos/o/r/git/trees/policy-tree"] = {"tree": [{"path": "config.json"}]}


def chain(routes, *steps, made_by=None):
    """Main's history from its head: (commit, parents, id of its .sdlc tree or None) per commit.

    Commits are GitHub-made and signed unless made_by maps a commit to (committer email, verified)."""
    made_by = made_by or {}
    routes[HISTORY] = [{"sha": sha, "parents": [{"sha": p} for p in parents],
                        "commit": {"tree": {"sha": f"root-{sha}"},
                                   "committer": {"name": "GitHub", "email": made_by.get(sha, ("noreply@github.com", True))[0]},
                                   "verification": {"verified": made_by.get(sha, ("noreply@github.com", True))[1]}}}
                       for sha, parents, _ in steps]
    for sha, _, policy in steps:
        routes[f"repos/o/r/git/trees/root-{sha}"] = {"tree": [{"path": ".sdlc", "type": "tree", "sha": policy}]
                                                     if policy else [{"path": "README.md", "type": "blob", "sha": "x"}]}


def maintenance_routes():
    """A 2.x candidate: declared on main by reviewed PR 5, one fix merged into 2.x by reviewed PR 7."""
    routes = default_routes()
    routes[f"repos/o/r/compare/{SHA}...main"] = {"status": "diverged"}
    routes["repos/o/r/commits/main"] = {"sha": MAIN_HEAD}
    has_config(routes, MAIN_HEAD, DECL, DECL_PARENT, DECL_HEAD, DECL_MERGE_BASE, LATER, MERGE, REVOKE)
    for sha in (MAIN_HEAD, DECL, DECL_HEAD, MERGE):
        routes[f"repos/o/r/contents/.sdlc/config.json?ref={sha}"] = contents(DECLARED)
    routes[f"repos/o/r/contents/.sdlc/config.json?ref={LATER}"] = contents(dict(DECLARED, required_checks=["ci"]))
    for sha in (DECL_PARENT, DECL_MERGE_BASE, REVOKE):
        routes[f"repos/o/r/contents/.sdlc/config.json?ref={sha}"] = contents(UNDECLARED)
    chain(routes, (MAIN_HEAD, [DECL], "declared"), (DECL, [DECL_PARENT], "declared"), (DECL_PARENT, [], "undeclared"))
    routes[f"repos/o/r/commits/{DECL}/pulls?per_page=100&page=1"] = [pr(5, DECL_HEAD, base_sha=DECL_BASE, merge=DECL)]
    routes["repos/o/r/pulls/5/reviews?per_page=100&page=1"] = approved(DECL_HEAD)
    routes[f"repos/o/r/compare/{DECL_BASE}...{DECL_HEAD}"] = {"merge_base_commit": {"sha": DECL_MERGE_BASE}}
    routes[f"repos/o/r/compare/{SHA}...refs/heads/2.x"] = {"status": "identical"}
    routes[f"repos/o/r/compare/{MAIN_HEAD}...{SHA}?per_page=100&page=1"] = {"commits": [{"sha": FIX}], "total_commits": 1}
    routes[f"repos/o/r/commits/{FIX}?per_page=100&page=1"] = {"files": [{"filename": "app.py"}]}
    routes[f"repos/o/r/commits/{FIX}/pulls?per_page=100&page=1"] = [pr(7, FIX_HEAD, base_ref="2.x", merge=FIX)]
    routes["repos/o/r/pulls/7/reviews?per_page=100&page=1"] = approved(FIX_HEAD)
    return routes


class MaintenanceBranchTests(unittest.TestCase):
    def setUp(self):
        self.github = FakeGitHub(maintenance_routes())
        self.evidence = []
        stubs = [patch.object(r.e, "api", side_effect=self.github.api),
                 patch.object(r.review, "gh", side_effect=self.github.api),
                 patch.object(r.review, "published_local_evidence",
                              side_effect=lambda repo, pr, reviewers: self.evidence.append(pr["number"])),
                 patch.object(r.e, "trusted_receipt", return_value="https://evidence")]
        for stub in stubs:
            stub.start()
            self.addCleanup(stub.stop)

    def nominate(self, branch="2.x", **kwargs):
        with tempfile.TemporaryDirectory() as folder, contextlib.redirect_stdout(None):
            return r.nominate("o/r", 1, SHA, ART, [2], "Reviewer", Path(folder) / "candidate.json", branch=branch, **kwargs)

    def gate(self, candidate):
        self.github.routes["repos/o/r/issues/1/comments?per_page=100&page=1"] = nomination_comment(candidate)
        return r.gate("o/r", 1, SHA, ART, "Reviewer")

    def refused(self, message, **kwargs):
        with self.assertRaisesRegex(r.e.Failure, message):
            self.nominate(**kwargs)

    def refused_with(self, changes):
        for name, (message, change) in changes.items():
            with self.subTest(name):
                self.github.routes = maintenance_routes()
                self.github.routes.update(change)
                with self.assertRaisesRegex(r.e.Failure, message):
                    self.nominate()

    def test_declared_reviewed_branch_is_nominated_gated_and_promoted(self):
        candidate = self.nominate()
        self.assertEqual(candidate["branch"], "2.x")
        self.assertEqual(self.evidence, [5, 7])
        checked = self.gate(candidate)
        self.assertEqual(checked["candidate"], candidate)
        with tempfile.TemporaryDirectory() as folder:
            root = Path(folder) / "repo"
            root.mkdir()
            config = {"promotion": ['printf %s "$RELEASE_MAINTENANCE_BRANCH" > seen'],
                      "release_verification": ["true"], "rollback": ["true"]}
            with patch.object(r, "gate", return_value=dict(checked, config=config)), \
                 patch.object(r.e, "clean_head", return_value=SHA), patch.object(r.e, "config_at", return_value=config), \
                 contextlib.redirect_stdout(None):
                r.release(root, "o/r", 1, SHA, ART, "Reviewer", Path(folder) / "release")
            self.assertEqual((root / "seen").read_text(), "2.x")

    def later_change(self):
        """main: a later reviewed PR changes another key on top of the declaration."""
        chain(self.github.routes, (MAIN_HEAD, [LATER], "later"), (LATER, [DECL], "later"),
              (DECL, [DECL_PARENT], "declared"), (DECL_PARENT, [], "undeclared"))
        self.github.routes[f"repos/o/r/commits/{LATER}/pulls?per_page=100&page=1"] = [
            pr(6, DECL_HEAD, base_sha=DECL_BASE, merge=LATER)]

    def test_later_unrelated_reviewed_config_change_keeps_the_declaration(self):
        self.later_change()
        self.assertEqual(self.nominate()["branch"], "2.x")
        self.assertNotIn(f"repos/o/r/commits/{LATER}/pulls?per_page=100&page=1", self.github.calls)

    def test_declaration_merged_by_merge_commit(self):
        # PR 5 is merged by MERGE, whose first parent lacks the declaration. Main then contains the
        # PR head, so the "before" value must come from the PR's own base, never from main.
        chain(self.github.routes, (MAIN_HEAD, [MERGE], "declared"), (MERGE, [DECL_PARENT, DECL_HEAD], "declared"),
              (DECL_HEAD, [DECL_PARENT], "declared"), (DECL_PARENT, [], "undeclared"))
        self.github.routes[f"repos/o/r/commits/{MERGE}/pulls?per_page=100&page=1"] = [
            pr(5, DECL_HEAD, base_sha=DECL_PARENT, merge=MERGE)]
        self.github.routes[f"repos/o/r/compare/{DECL_PARENT}...{DECL_HEAD}"] = {"merge_base_commit": {"sha": DECL_MERGE_BASE}}
        self.github.routes[f"repos/o/r/compare/main...{DECL_HEAD}"] = {"merge_base_commit": {"sha": DECL_HEAD}}
        self.assertEqual(self.nominate()["branch"], "2.x")
        self.assertNotIn(f"repos/o/r/compare/main...{DECL_HEAD}", self.github.calls)

    def test_revoked_declaration_restored_by_a_pushed_merge_is_refused(self):
        # A reviewed PR revoked the declaration (REVOKE); a direct-pushed merge of an old branch restored it.
        # Path-filtered history would hide both and land on the reviewed DECL; the first-parent walk does not.
        chain(self.github.routes, (MAIN_HEAD, [REVOKE, DECL_HEAD], "declared"), (REVOKE, [DECL], "undeclared"),
              (DECL_HEAD, [DECL_PARENT], "declared"), (DECL, [DECL_PARENT], "declared"), (DECL_PARENT, [], "undeclared"))
        self.github.routes[f"repos/o/r/commits/{MAIN_HEAD}/pulls?per_page=100&page=1"] = []
        self.refused("no merged PR association")

    def side_first_merge(self, made_by=None):
        """main's head is a merge with a declared side branch first and the revoked main second."""
        chain(self.github.routes, (MAIN_HEAD, [SIDE, REVOKE], "declared"), (SIDE, [DECL], "declared"),
              (REVOKE, [DECL], "undeclared"), (DECL, [DECL_PARENT], "declared"), (DECL_PARENT, [], "undeclared"),
              made_by=made_by)
        has_config(self.github.routes, SIDE)
        self.github.routes[f"repos/o/r/contents/.sdlc/config.json?ref={SIDE}"] = contents(DECLARED)

    def merged_by(self, merge_pr):
        self.github.routes[f"repos/o/r/commits/{MAIN_HEAD}/pulls?per_page=100&page=1"] = [merge_pr]
        self.github.routes["repos/o/r/pulls/8/reviews?per_page=100&page=1"] = approved(merge_pr["head"]["sha"])

    def test_pushed_merge_with_the_side_branch_first_is_refused(self):
        self.side_first_merge()
        self.github.routes[f"repos/o/r/commits/{MAIN_HEAD}/pulls?per_page=100&page=1"] = []
        self.refused("no merged PR association")

    def test_pushed_merge_whose_parents_agree_is_refused(self):
        # Code review: M = [DECL, PUSH] holds the same value as both parents, hiding a reviewed REVOKE
        # and a direct PUSH that restored the declaration. Every merge must be a reviewed PR's merge.
        chain(self.github.routes, (MAIN_HEAD, [DECL, PUSH], "declared"), (PUSH, [REVOKE], "declared"),
              (REVOKE, [DECL], "undeclared"), (DECL, [DECL_PARENT], "declared"), (DECL_PARENT, [], "undeclared"))
        self.github.routes[f"repos/o/r/commits/{MAIN_HEAD}/pulls?per_page=100&page=1"] = []
        self.refused("no merged PR association")

    def test_hand_built_merge_must_match_its_pr_exactly(self):
        # Each case satisfies all conditions but one: GitHub made and signed the merge, it is the
        # PR's merge commit, and the PR head is among the other parents.
        own_merge = "must be a reviewed PR's own merge"
        github_pr = pr(8, REVOKE, merge=MAIN_HEAD)
        for name, merge_pr, made_by in (
                ("unsigned merge", github_pr, {MAIN_HEAD: ("noreply@github.com", False)}),
                ("merge committed by someone else", github_pr, {MAIN_HEAD: ("maintainer@example.com", True)}),
                ("another commit is the PR's merge", pr(8, REVOKE, merge=LATER), None),
                ("PR head is the first parent", pr(8, SIDE, merge=MAIN_HEAD), None)):
            with self.subTest(name):
                self.github.routes = maintenance_routes()
                self.side_first_merge(made_by)
                self.merged_by(merge_pr)
                self.refused(own_merge)

    def older_branch_merge(self, merge_pr):
        # PR 8 branched before the declaration; GitHub's merge puts main first, so the walk continues to DECL.
        chain(self.github.routes, (MAIN_HEAD, [DECL, OLD_HEAD], "declared"), (OLD_HEAD, [DECL_PARENT], "undeclared"),
              (DECL, [DECL_PARENT], "declared"), (DECL_PARENT, [], "undeclared"))
        self.merged_by(merge_pr)

    def test_reviewed_merge_of_a_branch_older_than_the_declaration_passes(self):
        # base.sha is stale (main moved while PR 8 was open), as on mandalore #139; GitHub's signature decides.
        self.older_branch_merge(pr(8, OLD_HEAD, base_sha=DECL_BASE, merge=MAIN_HEAD))
        self.assertEqual(self.nominate()["branch"], "2.x")
        self.assertEqual(self.evidence, [8, 5, 7])

    def test_merge_of_a_pr_into_another_branch_is_refused(self):
        self.older_branch_merge(pr(8, OLD_HEAD, base_ref="2.x", merge=MAIN_HEAD))
        self.refused("no merged PR association")

    def test_undeclared_or_candidate_only_declaration_is_refused(self):
        routes = self.github.routes
        routes[f"repos/o/r/contents/.sdlc/config.json?ref={SHA}"] = contents(
            dict(CANDIDATE_CONFIG, maintenance_branches=["2.x"]))
        for value in (UNDECLARED, dict(UNDECLARED, maintenance_branches=["3.x"])):
            with self.subTest(value=value):
                routes[f"repos/o/r/contents/.sdlc/config.json?ref={MAIN_HEAD}"] = contents(value)
                self.refused("2.x is not a declared maintenance branch")
        self.assertNotIn(f"repos/o/r/contents/.sdlc/config.json?ref={SHA}", self.github.calls)

    def test_invalid_declarations_are_refused(self):
        for value in ("2.x", ["2.x", "2.x"], ["2.x", "release/x"], ["2.x", "2.x/extra"], ["2.x", 2], {"2.x": True}):
            with self.subTest(value=value):
                self.github.routes[f"repos/o/r/contents/.sdlc/config.json?ref={MAIN_HEAD}"] = contents(
                    dict(UNDECLARED, maintenance_branches=value))
                self.refused("Invalid maintenance branch declaration")

    def test_duplicate_keys_in_the_policy_are_refused(self):
        # json.loads keeps the last duplicate, so a revocation could delete one copy and change nothing.
        import base64
        text = '{"maintenance_branches": ["2.x"], "validation": ["bin/ci"], "maintenance_branches": ["2.x"]}'
        duplicate = {"content": base64.b64encode(text.encode()).decode()}
        for sha in (MAIN_HEAD, DECL_PARENT):
            with self.subTest(sha=sha):
                self.github.routes = maintenance_routes()
                self.github.routes[f"repos/o/r/contents/.sdlc/config.json?ref={sha}"] = duplicate
                self.refused("duplicate key")

    def test_default_branch_cannot_be_declared(self):
        self.github.routes["repos/o/r"] = {"default_branch": "2.x"}
        self.github.routes["repos/o/r/commits/2.x"] = {"sha": MAIN_HEAD}
        self.refused("Invalid maintenance branch declaration")

    def test_unreviewed_declaration_is_refused(self):
        self.refused_with({
            "direct push": ("no merged PR association", {f"repos/o/r/commits/{DECL}/pulls?per_page=100&page=1": []}),
            "PR into another branch": ("no merged PR association", {f"repos/o/r/commits/{DECL}/pulls?per_page=100&page=1": [
                pr(5, DECL_HEAD, base_ref="2.x", base_sha=DECL_BASE, merge=DECL)]}),
            "unapproved PR": ("lacks independent", {"repos/o/r/pulls/5/reviews?per_page=100&page=1": []}),
            "PR diff did not make the change": ("not made by its reviewed PR", {
                f"repos/o/r/contents/.sdlc/config.json?ref={DECL_MERGE_BASE}": contents(DECLARED)}),
            "PR head differs": ("not made by its reviewed PR", {f"repos/o/r/contents/.sdlc/config.json?ref={DECL_HEAD}": contents(
                dict(DECLARED, maintenance_branches=["1.x", "2.x"]))}),
            "history unavailable": ("Cannot establish default branch history", {HISTORY: []}),
        })

    def test_direct_push_laundered_by_a_later_reviewed_pr_is_refused(self):
        self.later_change()
        self.github.routes[f"repos/o/r/commits/{DECL}/pulls?per_page=100&page=1"] = []
        self.refused("no merged PR association")

    def test_declaration_walk_fails_closed_at_its_bound(self):
        with patch.object(r, "DECLARATION_COMMITS", 1):
            self.refused("exceeds the review bound")

    def test_declaration_api_errors_never_read_as_absent(self):
        failed = r.e.Failure("GitHub request failed; no success attested")
        for route in (f"repos/o/r/git/trees/{DECL_PARENT}", f"repos/o/r/git/trees/root-{DECL_PARENT}", HISTORY):
            with self.subTest(route=route):
                self.github.routes = maintenance_routes()
                self.github.routes[route] = failed
                self.refused("GitHub request failed")

    def test_candidate_outside_the_branch_is_refused(self):
        self.github.routes[f"repos/o/r/compare/{SHA}...refs/heads/2.x"] = {"status": "diverged"}
        self.refused("must be on maintenance branch 2.x")

    def test_transition_policy_cannot_be_combined(self):
        self.refused("transition policy", policy_sha="f" * 40)
        self.assertEqual(self.github.calls, IDENTITY)
        candidate = self.nominate()
        self.github.calls.clear()
        with self.assertRaisesRegex(r.e.Failure, "transition policy"):
            self.gate(dict(candidate, policy_sha="f" * 40))
        self.assertEqual(self.github.calls, IDENTITY + ON_DEFAULT + NOMINATION_READ)

    def test_unreviewed_or_misdirected_range_commit_is_refused(self):
        self.refused_with({
            "no PR": ("no merged PR association", {f"repos/o/r/commits/{FIX}/pulls?per_page=100&page=1": []}),
            "PR into main": ("no merged PR association", {f"repos/o/r/commits/{FIX}/pulls?per_page=100&page=1": [pr(7, FIX_HEAD, merge=FIX)]}),
            "unapproved PR": ("lacks independent", {"repos/o/r/pulls/7/reviews?per_page=100&page=1": []}),
        })

    def test_range_fails_closed_at_its_bound(self):
        self.github.routes[f"repos/o/r/compare/{MAIN_HEAD}...{SHA}?per_page=100&page=1"] = {
            "commits": [{"sha": FIX}] * 100, "total_commits": 101}
        with patch.object(r, "RANGE_PAGES", 1):
            self.refused("Maintenance range exceeds the review bound")

    def test_gate_rechecks_the_branch_even_on_the_default_branch(self):
        candidate = self.nominate()
        self.github.routes[f"repos/o/r/compare/{SHA}...main"] = {"status": "ahead"}
        self.github.routes[f"repos/o/r/contents/.sdlc/config.json?ref={MAIN_HEAD}"] = contents(UNDECLARED)
        with self.assertRaisesRegex(r.e.Failure, "2.x is not a declared maintenance branch"):
            self.gate(candidate)


class MaintenanceFinalizeTests(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory()
        self.addCleanup(self.temp.cleanup)
        self.folder = Path(self.temp.name)
        self.candidate = {"repo": "o/r", "issue": 1, "sha": SHA, "artifact": ART, "branch": "2.x"}
        self.github = FakeGitHub({
            "graphql": {"data": {"repository": {"latestRelease": {"tagCommit": {"oid": MAIN_HEAD}}}}},
            "repos/o/r": {"default_branch": "main"},
            f"repos/o/r/compare/{MAIN_HEAD}...main": {"status": "identical"},
            f"repos/o/r/compare/{SHA}...main": {"status": "diverged"},
        })
        self.tags("v2.6.1")
        redactor = r.e.Redactor({f"{HOME}/synthuser"}, {"/private/tmp", "/tmp"}, {"synthuser"})
        stubs = [patch.object(r, "gate", return_value={"candidate": self.candidate,
                                                       "config": {"release_verification": ["bin/verify"]}}),
                 patch.object(r.e, "local_redactor", return_value=redactor),
                 patch.object(r.e, "api", side_effect=self.github.api)]
        for stub in stubs:
            stub.start()
            self.addCleanup(stub.stop)

    def tags(self, *names):
        # Tags on other commits are listed too and must not count for or against the candidate.
        self.github.routes["repos/o/r/tags?per_page=100&page=1"] = [{"name": "v3.0.0", "commit": {"sha": MAIN_HEAD}}] + [
            {"name": n, "commit": {"sha": SHA}} for n in names]

    def latest(self, sha):
        self.github.routes["graphql"] = {"data": {"repository": {"latestRelease": {"tagCommit": {"oid": sha}}}}}

    def finalize(self):
        receipt = {"candidate": self.candidate, "state": "verified",
                   "commands": [{"phase": "release_verification", "command": "bin/verify", "exit_code": 0,
                                 "log": "command-1.log", "sha256": r.e.sha256(b"ok\n")}]}
        (self.folder / "command-1.log").write_bytes(b"ok\n")
        (self.folder / "release.json").write_text(json.dumps(receipt))
        with contextlib.redirect_stdout(None):
            r.finalize(self.folder / "release.json", "Reviewer", True, "Released 2.6.1")

    def receipts(self):
        return [p for p in self.github.posts if "sdlc-release-v1" in p["body"]]

    def test_in_line_tag_and_default_branch_latest_pass(self):
        for tags in (["v2.6.1"], ["2.6.1", "prod-2026.12.01-aaaaaaa"]):
            with self.subTest(tags=tags):
                self.tags(*tags)
                self.finalize()
        self.assertEqual(len(self.receipts()), 2)

    def test_no_latest_release_passes(self):
        self.github.routes["graphql"] = {"data": {"repository": {"latestRelease": None}}}
        self.finalize()
        self.assertEqual(len(self.receipts()), 1)

    def test_out_of_line_or_missing_version_tag_is_refused_before_posting(self):
        for tags, message in ((["v3.0.0"], "outside 2"), (["v2.6.1", "v3.0.0"], "outside 2"),
                              (["v20.1.0"], "outside 2"), (["prod-2026.12.01-aaaaaaa"], "needs a 2"), ((), "needs a 2")):
            with self.subTest(tags=tags):
                self.tags(*tags)
                with self.assertRaisesRegex(r.e.Failure, message):
                    self.finalize()
        self.assertEqual(self.github.posts, [])

    def test_latest_off_the_default_branch_or_unknown_is_refused(self):
        unknown = "Cannot establish the latest release"
        for response, message in (({"data": {"repository": {"latestRelease": {"tagCommit": {"oid": SHA}}}}},
                                   "latest release is not on the default branch"),
                                  ({"data": {"repository": None}}, unknown), ({"data": {"repository": {}}}, unknown),
                                  ({"data": {"repository": {"latestRelease": {"tagCommit": None}}}}, unknown),
                                  ({"errors": [{"message": "denied"}]}, unknown),
                                  ({"data": {"repository": {"latestRelease": None}}, "errors": [{"message": "partial"}]},
                                   unknown),
                                  (r.e.Failure("GitHub request failed; no success attested"), "GitHub request failed")):
            with self.subTest(response=response):
                self.github.routes["graphql"] = response
                with self.assertRaisesRegex(r.e.Failure, message):
                    self.finalize()
        self.assertEqual(self.github.posts, [])

    def test_refused_finalize_passes_on_rerun_once_corrected(self):
        self.tags("prod-2026.12.01-aaaaaaa")
        with self.assertRaisesRegex(r.e.Failure, "tag it and rerun finalize"):
            self.finalize()
        self.tags("prod-2026.12.01-aaaaaaa", "v2.6.1")
        self.latest(SHA)
        with self.assertRaisesRegex(r.e.Failure, "mark a default-branch release latest and rerun finalize"):
            self.finalize()
        self.assertEqual(self.github.posts, [])
        self.latest(MAIN_HEAD)
        self.finalize()
        self.assertEqual(len(self.receipts()), 1)


if __name__ == "__main__":
    unittest.main()
