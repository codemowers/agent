import importlib.util
import os
from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch

spec = importlib.util.spec_from_file_location('cluster_mcp', Path(__file__).resolve().parents[1] / 'scripts/configure-cluster-mcp.py')
m = importlib.util.module_from_spec(spec)
spec.loader.exec_module(m)

class ClusterMCPTests(unittest.TestCase):
    def test_preserves_jsonc_settings_and_other_servers(self):
        for version in [1, 2]:
            with tempfile.TemporaryDirectory() as directory, patch.dict(os.environ, {'XDG_CONFIG_HOME': directory}):
                target = Path(directory) / 'opencode/opencode.jsonc'
                target.parent.mkdir()
                servers = '"servers": {"other": {"url":"https://other/",},},' if version == 2 else '"other": {"url":"https://other/",},'
                original = '{// comment\n"literal":",}", "model":"keep", "mcp": {' + servers + '},}'
                target.write_text(original)
                m.write_opencode([{'id': 'cluster-demo-browser', 'url': 'https://dashboard/mcp/browser', 'clientId': 'native'}], version)
                result = m.jsonc(target.read_text())
                self.assertEqual(result['model'], 'keep')
                self.assertEqual(result['literal'], ',}')
                entries = result['mcp']['servers'] if version == 2 else result['mcp']
                self.assertIn('other', entries)
                self.assertEqual(entries['cluster-demo-browser']['oauth'], {('client_id' if version == 2 else 'clientId'): 'native'})
                self.assertEqual(next(target.parent.glob('*.backup-*')).read_text(), original)

    def test_discovery_filters_denied_and_private_servers(self):
        import json
        calls = []
        def run(argv, optional=False):
            calls.append(argv)
            if 'get' in argv:
                return json.dumps({'items': [{'metadata': {'name': name}, 'spec': {'url': url}} for name, url in [('allowed', 'https://public/mcp'), ('denied', 'https://denied/mcp'), ('internal', 'http://private.svc/mcp')]]}) if 'clustermcpservers.codemowers.ai' in argv else '{"items":[]}'
            return None if any('/denied' in a for a in argv) else 'yes\n'
        with patch.object(m, 'run', run):
            entries = m.discover(['kubectl', '--context', 'test'], ['demo'])
        self.assertEqual([x['name'] for x in entries], ['allowed'])
        self.assertTrue(any('clustermcpservers.codemowers.ai/denied' in c for c in calls))

if __name__ == '__main__':
    unittest.main()
