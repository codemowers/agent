#!/usr/bin/env python3
"""Discover permitted public MCP registrations and configure laptop coding CLIs."""
import argparse
import hashlib
import json
import os
from pathlib import Path
import re
import shlex
import shutil
import subprocess
import sys
import tempfile
import time
import urllib.request
from urllib.parse import urlparse


def run(argv, optional=False):
    result = subprocess.run(argv, text=True, capture_output=True)
    if result.returncode:
        if optional:
            return None
        raise RuntimeError(f'{shlex.join(argv)} failed: {result.stderr.strip()}')
    return result.stdout


def public_url(value):
    u = urlparse(value)
    return u.scheme == 'https' and bool(u.hostname) and not u.username and not u.password and not u.fragment


def discover(kube, namespaces):
    found = []
    scopes = [('clustermcpservers', None)] + [('mcpservers', ns) for ns in namespaces]
    for resource, namespace in scopes:
        scope = ['-n', namespace] if namespace else []
        output = run(kube + ['get', resource + '.codemowers.ai'] + scope + ['-o', 'json'], optional=True)
        if output is None:
            print(f'Cannot list {resource} in {namespace or "cluster"}; skipping that inventory.', file=sys.stderr)
            continue
        for item in json.loads(output)['items']:
            meta, spec = item['metadata'], item['spec']
            name = meta['name']
            permitted = run(kube + ['auth', 'can-i', 'use', resource + '.codemowers.ai/' + name] + scope, optional=True)
            if permitted is None or permitted.strip() != 'yes':
                continue
            annotations = meta.get('annotations', {})
            url = annotations.get('codemowers.ai/public-url', spec['url'])
            if not public_url(url):
                print(f'{namespace or "cluster"}/{name}: permitted but no public HTTPS endpoint advertised.', file=sys.stderr)
                continue
            if spec.get('credential'):
                print(f'{name}: requires your own API credential; not copying an Agent Secret.', file=sys.stderr)
                continue
            entry = {'name': name, 'namespace': namespace or 'cluster', 'url': url,
                     'description': annotations.get('kubernetes.io/description', '')}
            config_url = annotations.get('codemowers.ai/client-config-url')
            if config_url:
                if not public_url(config_url) or urlparse(config_url).netloc != urlparse(url).netloc:
                    raise RuntimeError(f'{name}: client-config URL must use the public MCP HTTPS origin')
                with urllib.request.urlopen(config_url, timeout=15) as response:
                    config = json.loads(response.read(65536))
                if not config.get('clientId'):
                    raise RuntimeError(f'{name}: missing public OAuth client ID')
                entry['clientId'] = annotations.get('codemowers.ai/oauth-client-id') or config.get('nativeClientId') or config['clientId']
            found.append(entry)
    return sorted(found, key=lambda x: (x['namespace'], x['name']))


def jsonc(text):
    # Strip comments outside strings, retaining escaped quotes and URL slashes.
    pattern = r'"(?:\\.|[^"\\])*"|//[^\n]*|/\*[\s\S]*?\*/'
    text = re.sub(pattern, lambda m: m[0] if m[0].startswith('"') else '', text)
    return json.loads(re.sub(r'"(?:\\.|[^"\\])*"|,\s*(?=[}\]])', lambda m: m[0] if m[0].startswith('"') else '', text))


def write_opencode(servers, version):
    base = Path(os.environ.get('XDG_CONFIG_HOME', str(Path.home() / '.config'))) / 'opencode'
    paths = [base / 'opencode.jsonc', base / 'opencode.json']
    existing = [p for p in paths if p.exists()]
    if len(existing) > 1:
        raise RuntimeError('Both OpenCode JSON and JSONC exist; resolve the config precedence before applying.')
    target = existing[0] if existing else paths[1]
    config = jsonc(target.read_text()) if target.exists() else {}
    mcp = config.setdefault('mcp', {})
    settings = mcp.setdefault('servers', {}) if version >= 2 else mcp
    for server in servers:
        value = {'type': 'remote', 'url': server['url']}
        if server.get('clientId'):
            value['oauth'] = {('client_id' if version >= 2 else 'clientId'): server['clientId']}
        old = settings.get(server['id'])
        if old and old.get('url') != server['url']:
            raise RuntimeError(f'OpenCode entry {server["id"]} has a different URL; refusing to overwrite.')
        settings[server['id']] = dict(old or {}, **value)
    target.parent.mkdir(parents=True, exist_ok=True)
    if target.exists():
        backup = target.with_name(target.name + f'.backup-{time.time_ns()}')
        shutil.copy2(target, backup)
        os.chmod(backup, 0o600)
        print(f'Backed up {target} to {backup}; rewritten as JSON, with settings preserved.')
    fd, temporary = tempfile.mkstemp(dir=target.parent, prefix='.mcp-')
    try:
        with os.fdopen(fd, 'w') as stream:
            json.dump(config, stream, indent=2)
            stream.write('\n')
        os.replace(temporary, target)
    finally:
        if os.path.exists(temporary):
            os.unlink(temporary)
    print(f'Configured {target}')


def configure(servers, clients):
    if 'opencode' in clients:
        version = run(['opencode', '--version'])
        match = re.search(r'(\d+)\.', version)
        if not match:
            raise RuntimeError('Cannot determine OpenCode major version')
        write_opencode(servers, int(match[1]))
    for client in clients:
        if client == 'opencode':
            continue
        for server in servers:
            name, url = server['id'], server['url']
            old = run([client, 'mcp', 'get', name], optional=True)
            if old:
                if url not in old:
                    raise RuntimeError(f'{client} entry {name} exists with a different URL; refusing to replace.')
                print(f'{client}: {name} already configured')
                continue
            if client == 'codex':
                args = [client, 'mcp', 'add', name, '--url', url]
                if server.get('clientId'):
                    args += ['--oauth-client-id', server['clientId'], '--oauth-resource', url]
            else:
                args = [client, 'mcp', 'add', '--scope', 'user', '--transport', 'http']
                if server.get('clientId'):
                    args += ['--client-id', server['clientId']]
                args += [name, url]
            print(shlex.join(args), flush=True)
            subprocess.run(args, check=True)
    for server in servers:
        if server.get('clientId'):
            for client in clients:
                command = ([client, 'mcp', 'auth', server['id']] if client == 'opencode' else
                           [client, 'mcp', 'login', server['id']] if client == 'codex' else None)
                print('Sign in: ' + (shlex.join(command) if command else f'Claude Code /mcp → {server["id"]} → Authenticate'))


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--context', required=True, help='Existing kubeconfig context; never switches current context')
    parser.add_argument('-n', '--namespace', action='append', required=True, help='Namespace to inspect; repeat for projects')
    parser.add_argument('--client', choices=['all', 'opencode', 'claude', 'codex'], default='all')
    parser.add_argument('--apply', action='store_true', help='Write configs; without this flag only discover and preview')
    options = parser.parse_args()
    kube = ['kubectl', '--context', options.context, '--request-timeout=15s']
    servers = discover(kube, list(dict.fromkeys(options.namespace)))
    prefix = 'cluster-' + hashlib.sha256(options.context.encode()).hexdigest()[:8]
    for server in servers:
        server['id'] = prefix + '-' + server['namespace'] + '-' + server['name']
    print(json.dumps(servers, indent=2))
    if options.apply:
        clients = [c for c in ['opencode', 'claude', 'codex'] if shutil.which(c)] if options.client == 'all' else [options.client]
        if not clients:
            raise RuntimeError('No requested coding CLI is installed')
        configure(servers, clients)
    else:
        print('Preview only. Add --apply to configure installed clients.', file=sys.stderr)


if __name__ == '__main__':
    try:
        main()
    except (RuntimeError, OSError, ValueError) as error:
        sys.exit(str(error))
