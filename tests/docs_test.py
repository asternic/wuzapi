"""Run with python3 -m unittest discover -s tests -p '*_test.py' (requires PyYAML)."""
import json
from pathlib import Path
import re
import unittest
import yaml

ROOT = Path(__file__).resolve().parents[1]
NEW_PATHS = {
    '/chat/markplayed', '/chat/star', '/chat/pinchat', '/chat/mute',
    '/chat/unread', '/labels/edit', '/labels/chat', '/labels/message',
    '/chat/poll/vote', '/user/business-profile',
}


class UniqueKeyLoader(yaml.SafeLoader):
    """Reject repeated keys before PyYAML discards the first definition."""

    def construct_mapping(self, node, deep=False):
        seen = {}
        for key_node, _ in node.value:
            key = self.construct_object(key_node, deep=deep)
            if key in seen:
                raise yaml.constructor.ConstructorError(
                    f"first definition of {key!r}", seen[key],
                    f"duplicate key {key!r}", key_node.start_mark,
                )
            seen[key] = key_node.start_mark
        return super().construct_mapping(node, deep=deep)


def load_spec(text):
    return yaml.load(text, Loader=UniqueKeyLoader)


class OpenAPILoaderTests(unittest.TestCase):
    def test_rejects_duplicate_paths_and_nested_fields(self):
        for text, key in [
            ('paths:\n  /group/stats: {}\n  "/group/stats": {}', '/group/stats'),
            ('paths: { /example: { get: { summary: first, summary: second } } }', 'summary'),
        ]:
            with self.subTest(key=key):
                with self.assertRaisesRegex(yaml.constructor.ConstructorError, f"duplicate key '{key}'"):
                    load_spec(text)


class DocumentationTests(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.spec = load_spec((ROOT / 'static/api/spec.yml').read_text())
        cls.html = (ROOT / 'static/docs/index.html').read_text()

    def test_new_endpoints_match_registered_routes_and_have_examples(self):
        routes = (ROOT / 'routes.go').read_text()
        for path in NEW_PATHS:
            with self.subTest(path=path):
                self.assertIn('"' + path + '"', routes)
                operation = self.spec['paths'][path]['post']
                self.assertEqual(operation['security'], [{'ApiKeyAuth': []}])
                request = operation['requestBody']['content']['application/json']
                self.assertTrue(set(request['schema']['required']) <= request['example'].keys())
                self.assertIn('200', operation['responses'])
                self.assertIn(path, self.html)
                self.assertIn('Stdio', operation['description'])

    def test_mention_all_is_available_on_all_supported_schemas(self):
        for name in ['MessageText', 'MessageImage', 'MessageVideo', 'MessageDocument']:
            self.assertEqual(self.spec['definitions'][name]['properties']['MentionAll']['type'], 'boolean')
        edit = self.spec['paths']['/chat/send/edit']['post']['requestBody']['content']['application/json']['schema']
        self.assertEqual(edit['properties']['MentionAll']['type'], 'boolean')
        self.assertIn('ContextInfo.MentionedJID', self.html)

    def test_boolean_false_and_empty_poll_votes_are_documented(self):
        for path, boolean in [('/chat/star','Star'),('/chat/pinchat','Pin'),('/chat/mute','Mute'),('/chat/unread','Unread'),('/labels/edit','Deleted'),('/labels/chat','Labeled'),('/labels/message','Labeled')]:
            schema = self.spec['paths'][path]['post']['requestBody']['content']['application/json']['schema']
            self.assertIn(boolean,schema['required'])
            self.assertNotIn('enum',schema['properties'][boolean])
        schema = self.spec['paths']['/chat/poll/vote']['post']['requestBody']['content']['application/json']['schema']
        self.assertIn('Options',schema['required'])
        self.assertNotIn('minItems',schema['properties']['Options'])
        self.assertIn('Empty array retracts',schema['properties']['Options']['description'])

    def test_html_examples_are_valid_json_and_new_anchor_is_unique(self):
        import html
        for text in re.findall(r'<code class="language-json">(.*?)</code>',self.html,re.S):
            # Legacy docs include illustrative placeholders; verify new endpoint examples only.
            decoded=html.unescape(text)
            if '"MentionAll"' in decoded or '"LabelID"' in decoded or '"Options"' in decoded:
                json.loads(decoded)
        self.assertEqual(self.html.count('id="labels"'),1)

    def test_community_newsletter_and_group_metric_routes_documented(self):
        routes = (ROOT / 'routes.go').read_text()
        expected = {
            '/newsletter/create': 'post',
            '/newsletter/info': 'get',
            '/newsletter/messages': 'get',
            '/newsletter/updates': 'get',
            '/newsletter/subscribe': 'post',
            '/newsletter/react': 'post',
            '/newsletter/markviewed': 'post',
            '/community/list': 'get',
            '/community/link': 'post',
            '/community/unlink': 'post',
            '/community/subgroups': 'get',
            '/community/participants': 'get',
            '/group/members/export': 'get',
            '/group/stats': 'get',
        }
        for path, method in expected.items():
            with self.subTest(path=path, method=method):
                self.assertRegex(routes, rf'Handle\("{re.escape(path)}",[^\n]+\.Methods\("{method.upper()}"\)')
                self.assertIn(path, self.spec['paths'])
                operation = self.spec['paths'][path][method]
                self.assertEqual(operation['security'], [{'ApiKeyAuth': []}])
                self.assertIn('200', operation['responses'])
                self.assertIn('stdio', operation['description'].lower())
                self.assertIn(path.strip('/').replace('/', '.'), operation['description'])

    def test_newsletter_limits(self):
        paths = self.spec['paths']

        def properties(path):
            body = paths[path]['post']['requestBody']
            return body['content']['application/json']['schema']['properties']

        create = properties('/newsletter/create')
        self.assertEqual(create['Name']['minLength'], 1)
        self.assertIn('5 MiB', create['Picture']['description'])
        self.assertIn('512 KiB', paths['/newsletter/create']['post']['description'])
        info = paths['/newsletter/info']['get']
        params = {p['name']: p['schema'] for p in info['parameters']}
        self.assertEqual(set(params), {'jid', 'code'})
        self.assertEqual(params['code']['minLength'], 1)
        ids = properties('/newsletter/markviewed')['ServerIDs']
        self.assertEqual((ids['minItems'], ids['maxItems']), (1, 100))
        self.assertEqual(ids['items']['minimum'], 1)
        for route, cursor, minimum, required in [
            ('messages', 'before', 0, False),
            ('updates', 'after', 1, True),
        ]:
            with self.subTest(cursor=cursor):
                params = paths['/newsletter/' + route]['get']['parameters']
                param = next(p for p in params if p['name'] == cursor)
                self.assertEqual(param.get('required', False), required)
                self.assertEqual(param['schema']['minimum'], minimum)
                self.assertEqual(param['schema']['maximum'], 1 << 30)

    def test_group_stats_timezone_and_truncation(self):
        stats = self.spec['paths']['/group/stats']['get']
        params = {p['name']: p['schema'] for p in stats['parameters']}
        self.assertEqual(params['tz']['default'], 'America/Sao_Paulo')
        response = stats['responses']['200']['content']['application/json']['schema']
        truncated = response['properties']['data']['properties']['Truncated']
        self.assertEqual(truncated['type'], 'boolean')
        self.assertIn('200,000', truncated['description'])


if __name__ == '__main__':
    unittest.main()
