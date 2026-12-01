"""Check the trust policy for repository CI actions without contacting GitHub."""
from pathlib import Path
import re
import unittest


class ActionPolicy(unittest.TestCase):
    def test_external_actions_use_full_commits(self):
        workflows = Path(__file__).resolve().parents[1] / ".github" / "workflows"
        for workflow in workflows.glob("*.y*ml"):
            for line in workflow.read_text().splitlines():
                match = re.match(r"\s*(?:-\s+)?uses:\s*([^\s#]+)", line)
                if match and not match[1].startswith("./"):
                    with self.subTest(workflow=workflow.name, action=match[1]):
                        self.assertRegex(match[1], r"@[0-9a-f]{40}$")
