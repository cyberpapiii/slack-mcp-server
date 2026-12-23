"""Independent wire checks. Only launch isolated demo binaries with empty homes."""
import contextlib
import http.client
import itertools
import json
import pathlib
import select
import socket
import subprocess
import sys
import tempfile
import time

MODERN = '2026-07-28'
CLIENT = {'name': 'wire-check', 'version': '1'}
IDS = itertools.count(1)
TOOL_COUNTS = {'legacy-full': 73, 'daily-power': 17}
META = {'io.modelcontextprotocol/protocolVersion': MODERN,
        'io.modelcontextprotocol/clientCapabilities': {},
        'io.modelcontextprotocol/clientInfo': CLIENT}


def request(method, params=None, modern=True):
    data = dict(params or {})
    if modern:
        data.setdefault('_meta', META)
    return dict(jsonrpc='2.0', id=next(IDS), method=method, params=data)


@contextlib.contextmanager
def demo(binary, preset='legacy-full', port=None, transport='http'):
    with tempfile.TemporaryDirectory() as home:
        env = dict(HOME=home, SLACK_MCP_XOXC_TOKEN='demo', SLACK_MCP_XOXD_TOKEN='demo',
                   SLACK_MCP_LOG_LEVEL='error', SLACK_MCP_TOOL_PRESET=preset)
        if port:
            env.update(SLACK_MCP_HOST='127.0.0.1', SLACK_MCP_PORT=str(port),
                       SLACK_MCP_API_KEY='wire-fixture')
        cmd = [str(pathlib.Path(binary).resolve()), '--transport', transport if port else 'stdio']
        with subprocess.Popen(cmd, cwd=home, env=env, stdin=subprocess.PIPE,
                              stdout=subprocess.PIPE, bufsize=0) as proc:
            try:
                yield proc
            finally:
                proc.terminate()
                try:
                    proc.wait(timeout=3)
                except subprocess.TimeoutExpired:
                    proc.kill()


def stdio(proc, data):
    proc.stdin.write(json.dumps(data).encode() + b'\n')
    if 'id' not in data:
        return
    while select.select([proc.stdout], [], [], 5)[0]:
        reply = json.loads(proc.stdout.readline())
        if reply.get('id') == data['id']:
            return reply
    raise TimeoutError(data['method'])


def check(reply, cache=False):
    assert 'result' in reply, reply.get('error')
    result = reply['result']
    assert result.get('resultType') == 'complete', list(result)
    if cache:
        assert result['cacheScope'] == 'private' and result['ttlMs'] == 0
    return result


def catalog(binary, version, preset='legacy-full'):
    with demo(binary, preset) as p:
        modern = version == MODERN
        if modern:
            discovery = check(stdio(p, request('server/discover')), True)
            assert MODERN in discovery['supportedVersions']
        else:
            info = dict(protocolVersion=version, capabilities={}, clientInfo=CLIENT)
            init = stdio(p, request('initialize', info, False))
            assert init['result']['protocolVersion'] == version
            stdio(p, dict(jsonrpc='2.0', method='notifications/initialized'))
        reply = stdio(p, request('tools/list', modern=modern))
        result = check(reply, True) if modern else reply['result']
        tools = result['tools']
        if modern:
            assert tools == check(stdio(p, request('tools/list')), True)['tools']
            resources = check(stdio(p, request('resources/list')), True)['resources']
            assert len(resources) == 2
            for item in resources:
                check(stdio(p, request('resources/read', dict(uri=item['uri']))), True)
            status = check(stdio(p, request('tools/call', dict(name='slack_auth_status', arguments={}))))
            assert not status.get('isError')
            assert 'error' in stdio(p, request('ping', {'_meta': {
                **META, 'io.modelcontextprotocol/protocolVersion': '2099-01-01'}}))
        size = len(json.dumps(tools, separators=(',', ':')).encode())
        print(version, preset, len(tools), size)
        # Leave headroom for small wording changes. Review material context growth.
        budgets = {'legacy-full': 86000, 'daily-power': 19000, 'research': 17000,
                   'triage': 13500, 'workspace': 9000, 'communication': 14500}
        assert size <= budgets[preset], (preset, size, budgets[preset])
        by_name = {t['name']: t for t in tools}
        assert len(by_name) == len(tools)
        return by_name


@contextlib.contextmanager
def listening(binary, transport):
    """A network server that must also stop cleanly when asked to."""
    with socket.socket() as sock:
        sock.bind(('127.0.0.1', 0))
        port = sock.getsockname()[1]
    with demo(binary, port=port, transport=transport) as p:
        for _ in range(200):
            assert p.poll() is None
            try:
                with socket.create_connection(('127.0.0.1', port), timeout=1):
                    break
            except ConnectionRefusedError:
                time.sleep(.01)
        yield port
        p.terminate()
        assert p.wait(timeout=3) == 0, 'SIGTERM is a clean stop'


def refuses_to_start(binary):
    with tempfile.TemporaryDirectory() as home:
        for transport, reason in [('carrier-pigeon', b'carrier-pigeon'), ('sse', b'SLACK_MCP_API_KEY')]:
            # No Slack credentials: the transport must be refused before they are looked for.
            run = subprocess.run([str(pathlib.Path(binary).resolve()), '--transport', transport],
                                 cwd=home, env={'HOME': home}, capture_output=True, timeout=5)
            assert run.returncode == 1 and reason in run.stdout + run.stderr, (transport, run)
    print('Unknown transport and missing API key refused at once')


def sse(binary):
    with listening(binary, 'sse') as port:
        for headers, want in [({}, 401), ({'Authorization': 'Bearer wire-fixture'}, 200)]:
            with contextlib.closing(http.client.HTTPConnection('127.0.0.1', port, timeout=4)) as conn:
                conn.request('GET', '/sse', headers=headers)
                assert conn.getresponse().status == want
    print('SSE auth and clean stop passed')


def network(binary):
    with listening(binary, 'http') as port:
        def post(method, params=None, **extra):
            headers = {'Content-Type': 'application/json', 'Accept': 'application/json, text/event-stream',
                       'MCP-Protocol-Version': MODERN, 'Mcp-Method': method,
                       'Authorization': 'Bearer wire-fixture', **extra}
            with contextlib.closing(http.client.HTTPConnection('127.0.0.1', port, timeout=4)) as conn:
                conn.request('POST', '/mcp', json.dumps(request(method, params)), headers)
                response = conn.getresponse()
                raw = response.read()
                if raw.startswith((b'event:', b'data:', b'id:', b':')):
                    raw = next(line[5:] for line in raw.splitlines() if line.startswith(b'data:'))
                return response.status, response.headers, raw

        code, headers, _ = post('server/discover', Authorization='')
        assert code == 401 and headers['WWW-Authenticate'].startswith('Bearer')
        assert post('tools/list', Origin='https://example.invalid')[0] == 403
        for method in ['server/discover', 'tools/list']:
            code, headers, body = post(method)
            assert code == 200 and not headers.get('Mcp-Session-Id'), (code, body[:160])
            check(json.loads(body), True)
        args = dict(name='slack_auth_status', arguments={})
        code, _, body = post('tools/call', args, **{'Mcp-Name': args['name']})
        assert code == 200 and not check(json.loads(body)).get('isError')
        for mismatch in [{'Mcp-Name': 'wrong'}, {'Mcp-Method': 'ping'}, {'MCP-Protocol-Version': '2099-01-01'}]:
            code, _, body = post('tools/call', args, **{'Mcp-Name': args['name'], **mismatch})
            assert code == 400 or 'error' in json.loads(body), mismatch
        print('HTTP discovery, auth, origin, headers and tool call passed')


def main(binary, baseline=None):
    for profile, size in TOOL_COUNTS.items():
        tools = catalog(binary, '2025-03-26', profile)
        assert len(tools) == size
        if baseline:
            old = catalog(baseline, '2025-03-26', profile)
            assert old.keys() == tools.keys()
            for name, item in old.items():
                schema = item['inputSchema']
                new = tools[name]['inputSchema']
                assert schema.get('required') == new.get('required'), name
                if item.get('outputSchema'):
                    assert item['outputSchema'] == tools[name].get('outputSchema'), name
                assert item.get('annotations') == tools[name].get('annotations'), name
                for key, spec in schema.get('properties', {}).items():
                    changed = new['properties'][key]
                    assert {k:v for k,v in spec.items() if k!='description'} == {
                        k:v for k,v in changed.items() if k!='description'}, (name,key)
    for version in ('2025-06-18', '2025-11-25', MODERN):
        assert len(catalog(binary, version)) == TOOL_COUNTS['legacy-full']
    for name in ['triage', 'research', 'communication', 'workspace']:
        catalog(binary, MODERN, name)
    network(binary)
    sse(binary)
    refuses_to_start(binary)


if __name__ == '__main__':
    if not __debug__:
        raise RuntimeError('assertions required')
    main(*sys.argv[1:])
