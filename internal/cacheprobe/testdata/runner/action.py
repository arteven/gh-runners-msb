#!/usr/bin/python3
"""PROBE for #62 (the image's Python: setup-python puts another one on PATH): runs a real JavaScript action the way the runner does.

  action.py run <owner/repo> [<input>=<value> ...]   its main step
  action.py post                                     post steps, last one first
  action.py env                                      what actions set, for eval in bash

The code is in /opt/probe/actions/<owner/repo>, taken by cache-probe.yml from
the hosted runner's own download. The job's token comes from a file that only
this script reads; it and its masked forms are removed from all output.
"""
import base64, glob, json, os, re, shlex, subprocess, sys, tempfile
import yaml

ACTIONS = os.environ.get("PROBE_ACTIONS", "/opt/probe/actions")
STATE = os.path.expanduser("~/.probe-actions.json")
TOKEN_FILE = os.path.expanduser("~/.probe-token")

try:
    with open(STATE) as f:
        saved = json.load(f)
except FileNotFoundError:
    saved = {"env": {}, "path": [], "post": []}
try:
    with open(TOKEN_FILE) as f:
        token = f.read()
except FileNotFoundError:
    token = ""
secrets = {token, base64.b64encode(f"x-access-token:{token}".encode()).decode()} if token else set()


def environment():
    env = {**os.environ, **saved["env"]}
    env["PATH"] = ":".join(saved["path"] + [os.environ["PATH"]])
    return env


def default(name, text, env):
    """Evaluates the few expressions that actions use as input defaults."""
    def one(m):
        e = m.group(1).strip()
        if "github.token" in e:
            return token
        if v := re.fullmatch(r"(github|runner)\.(\w+)", e):
            return env.get(f"{v[1]}_{v[2]}".upper(), "")
        print(f"action.py: input {name}: no value for the default {m.group(0)}")
        return ""
    return re.sub(r"\$\{\{(.*?)\}\}", one, text)


def read_file_command(path):
    """The NAME=VALUE and NAME<<DELIMITER format of GITHUB_ENV and the like."""
    out, lines = {}, open(path).read().splitlines()
    while lines:
        line = lines.pop(0)
        if m := re.match(r"([^=<]+)<<(.+)", line):
            value = []
            while (part := lines.pop(0)) != m[2]:
                value.append(part)
            out[m[1]] = "\n".join(value)
        elif "=" in line:
            k, v = line.split("=", 1)
            out[k] = v
    return out


def execute(name, script_key, given, state):
    directory = os.path.join(ACTIONS, name)
    meta = yaml.safe_load(open(glob.glob(directory + "/action.y*ml")[0]))
    runs = meta["runs"]
    if script_key not in runs:
        return 0
    env = environment()
    for k, spec in (meta.get("inputs") or {}).items():
        v = given.get(k)
        if v is None:
            v = (spec or {}).get("default")
            v = "" if v is None else str(v).lower() if isinstance(v, bool) else default(k, str(v), env)
        env["INPUT_" + k.replace(" ", "_").upper()] = v
    if unknown := set(given) - set(meta.get("inputs") or {}):
        sys.exit(f"action.py: {name} has no input {', '.join(unknown)}")
    env.update({"STATE_" + k: v for k, v in state.items()})
    env["GITHUB_ACTION_PATH"] = directory
    env["GITHUB_ACTION_REPOSITORY"] = name
    files = {}
    for k in ("ENV", "PATH", "OUTPUT", "STATE", "STEP_SUMMARY"):
        fd, files[k] = tempfile.mkstemp(dir=env["RUNNER_TEMP"])
        os.close(fd)
        env["GITHUB_" + k] = files[k]
    externals = os.environ.get("PROBE_EXTERNALS", "/home/runner/externals")
    node = f"{externals}/{runs['using']}/bin/node"
    if not os.path.exists(node):
        node = sorted(glob.glob(externals + "/node[0-9][0-9]/bin/node"))[-1]
    print(f"action.py: {name} {script_key}, using {runs['using']}, run by {node}", flush=True)
    os.makedirs(env["GITHUB_WORKSPACE"], exist_ok=True)
    p = subprocess.Popen([node, os.path.join(directory, runs[script_key])], cwd=env["GITHUB_WORKSPACE"], env=env,
                         stdin=subprocess.DEVNULL, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True, errors="replace")
    for line in p.stdout:
        if line.startswith("::add-mask::"):
            if mask := line[len("::add-mask::"):].strip():
                secrets.add(mask)
            continue
        for s in secrets:
            line = line.replace(s, "***")
        if not line.startswith("::debug::"):
            print(line, end="", flush=True)
    code = p.wait()
    saved["env"].update(read_file_command(files["ENV"]))
    # Each line goes in front of what is there, as on the runner.
    for line in open(files["PATH"]).read().splitlines():
        saved["path"].insert(0, line)
    state.update(read_file_command(files["STATE"]))
    for f in files.values():
        os.remove(f)
    if script_key == "main" and "post" in runs:
        saved["post"].append([name, given, state])
    return code


if sys.argv[1] == "env":
    for k, v in saved["env"].items():
        print(f"export {k}={shlex.quote(v)}")
    print("export PATH=" + shlex.quote(environment()["PATH"]))
    sys.exit()
if sys.argv[1] == "run":
    result = execute(sys.argv[2], "main", dict(a.split("=", 1) for a in sys.argv[3:]), {})
else:
    result = 0
    while saved["post"]:
        result = execute(*(lambda p: (p[0], "post", p[1], p[2]))(saved["post"].pop())) or result
with open(STATE, "w") as f:
    json.dump(saved, f)
sys.exit(result)
