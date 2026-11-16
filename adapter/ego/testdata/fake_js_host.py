#!/usr/bin/env python3
"""Execute ego CLI stdin JS against recorded listTaskSpaces state."""
import copy, fcntl, json, os, re, sys, tempfile

HERE = os.path.dirname(os.path.abspath(__file__))
PUBLIC = ("createdBy", "id", "name", "ownership", "profileId", "profileName", "recentTabTitles", "taskId")


class JSError(Exception):
    def __init__(self, message):
        self.message = str(message)
        super().__init__("Error: " + self.message)


def load_json(name):
    with open(os.path.join(HERE, name), encoding="utf-8") as f:
        return json.load(f)


def recorded_agent_space(name, space_id):
    agent = next((copy.deepcopy(r) for r in load_json("list_task_spaces_recorded.json") if r.get("name")), None)
    if agent is None:
        raise SystemExit("recorded listTaskSpaces fixture missing agent space")
    agent.update(name=name, id=space_id, ownership="agent", createdBy="agent", taskId="task-" + name)
    agent["_pages"] = copy.deepcopy(load_json("task_space_pages_recorded.json"))
    return agent


def parse_spaces(raw):
    text = raw.strip()
    if not text:
        return []
    data = json.loads(text)
    if not isinstance(data, list):
        raise SystemExit("EGO_FAKE_SPACES must be a JSON array of listTaskSpaces rows")
    return data


def with_spaces(path, fn):
    parent = os.path.dirname(path)
    if parent:
        os.makedirs(parent, exist_ok=True)
    lock_fd = os.open(path + ".lock", os.O_RDWR | os.O_CREAT, 0o600)
    try:
        fcntl.flock(lock_fd, fcntl.LOCK_EX)
        if os.path.isfile(path):
            with open(path, encoding="utf-8") as f:
                raw = f.read()
        else:
            raw = ""
        spaces = parse_spaces(raw)
        fn(spaces)
        tmp_fd, tmp_path = tempfile.mkstemp(prefix=os.path.basename(path) + ".", dir=parent or ".")
        with os.fdopen(tmp_fd, "w", encoding="utf-8") as tmp:
            json.dump(spaces, tmp, ensure_ascii=False)
            tmp.write("\n")
            tmp.flush()
            os.fsync(tmp.fileno())
        os.replace(tmp_path, path)
    finally:
        os.close(lock_fd)


class Box:
    def __init__(self, data):
        object.__setattr__(self, "_data", data)

    def __getattr__(self, item):
        data = object.__getattribute__(self, "_data")
        if item in data:
            return data[item]
        raise AttributeError(item)


class Page:
    def __init__(self, rec, pages):
        self._rec, self._pages = rec, pages

    def close(self):
        if os.environ.get("EGO_CLOSE_FAIL") == "1":
            raise JSError("fake page close failed")
        if os.environ.get("EGO_SKIP_PAGE_CLOSE") == "1":
            return
        self._pages[:] = [p for p in self._pages if p is not self._rec]


class TaskSpace:
    def __init__(self, rec, spaces):
        self._rec, self._spaces = rec, spaces
        rec.setdefault("_pages", [])
        if rec["_pages"] is None:
            rec["_pages"] = []
        self._pages = rec["_pages"]

    def pages(self):
        return [Page(p, self._pages) for p in list(self._pages)]

    def finish(self, _opts=None):
        if os.environ.get("EGO_CLEAN_FAIL") == "1":
            raise JSError("fake task space finish failed")
        if self._pages:
            self._rec["ownership"] = "user"
            return
        self._spaces[:] = [rec for rec in self._spaces if rec is not self._rec]


class Host:
    def __init__(self, spaces):
        self.spaces = spaces

    def listTaskSpaces(self):
        return [Box({k: rec.get(k) for k in PUBLIC}) for rec in self.spaces]

    def taskSpace(self, name, *args):
        if args:
            print("taskSpace-extra:" + json.dumps(list(args), ensure_ascii=False))
        for rec in self.spaces:
            if rec.get("name") == name:
                return TaskSpace(rec, self.spaces)
        raise JSError("task space not found")


def object_freeze(v):
    if isinstance(v, dict):
        return Box(v)
    return v


def console_log(*args):
    print(*args)


def js_typeof(v):
    if v is None:
        return "object"
    if isinstance(v, bool):
        return "boolean"
    if isinstance(v, (int, float)) and not isinstance(v, bool):
        return "number"
    if isinstance(v, str):
        return "string"
    if callable(v):
        return "function"
    return "object"


def _matching_paren(src, open_idx):
    depth = 0
    for j in range(open_idx, len(src)):
        if src[j] == "(":
            depth += 1
        elif src[j] == ")":
            depth -= 1
            if depth == 0:
                return src[open_idx + 1 : j], j + 1
    raise JSError("unbalanced paren")


def _rewrite_for(src):
    out, i, pat = [], 0, re.compile(r"\bfor\s*\(\s*const\s+(\w+)\s+of\s+")
    while True:
        m = pat.search(src[i:])
        if not m:
            out.append(src[i:])
            return "".join(out)
        start = i + m.start()
        open_idx = src.find("(", start)
        inner, nxt = _matching_paren(src, open_idx)
        name = m.group(1)
        expr = inner.split(" of ", 1)[1]
        out.append(src[i:start] + "for %s in %s" % (name, expr.strip()))
        i = nxt


def _rewrite_if(src):
    out, i, pat = [], 0, re.compile(r"\bif\s*\(")
    while True:
        m = pat.search(src[i:])
        if not m:
            out.append(src[i:])
            return "".join(out)
        start = i + m.start()
        open_idx = i + m.end() - 1
        inner, nxt = _matching_paren(src, open_idx)
        out.append(src[i:start] + "if " + inner)
        i = nxt


def _rewrite_freeze(src):
    prefix, i, out = "Object.freeze(", 0, []
    while True:
        j = src.find(prefix, i)
        if j < 0:
            out.append(src[i:])
            return "".join(out)
        out.append(src[i:j])
        obj, end = json.JSONDecoder().raw_decode(src, j + len(prefix))
        if end < len(src) and src[end] == ")":
            end += 1
        if not isinstance(obj, dict):
            raise JSError("Object.freeze argument must be an object")
        items = ", ".join("%s=%s" % (k, repr(v)) for k, v in obj.items())
        out.append("object_freeze(dict(%s))" % items)
        i = end


def js_to_py(src):
    src = src.replace("{ keep: [] }", "dict(keep=[])").replace("{keep:[]}", "dict(keep=[])")
    src = _rewrite_freeze(src)
    src = re.sub(r"\bawait\s+", "", src)
    src = re.sub(r"\basync\s+", "", src)
    src = src.replace("!==", "!=").replace("===", "==").replace("&&", " and ").replace(".startsWith", ".startswith")
    src = re.sub(r"\(([^()]+)\) \? ([^:?]+) : ([^;]+)", r"(\2 if (\1) else \3)", src)
    src = re.sub(r"\btypeof\s+(\w+)", r"js_typeof(\1)", src)
    src = re.sub(r"\bthrow new Error\((.*)\)\s*;?", r"raise JSError(\1)", src)
    src = _rewrite_for(src)
    src = _rewrite_if(src)
    src = re.sub(r"\bconst\s+", "", src)
    src = re.sub(r"\.\.\.(\w+)", r"*\1", src)
    src = re.sub(r"\bfunction\s+(\w+)\s*\(([^)]*)\)\s*", r"def \1(\2)", src)
    out, indent, i, buf = [], 0, 0, []

    def flush(suffix=""):
        line = "".join(buf).strip()
        buf.clear()
        if line:
            out.append("    " * indent + line + suffix)

    while i < len(src):
        ch = src[i]
        if ch == "{":
            flush(":")
            indent += 1
            i += 1
            continue
        if ch == "}":
            flush()
            indent -= 1
            i += 1
            continue
        if ch == "\n":
            flush()
            i += 1
            continue
        buf.append(ch)
        i += 1
    flush()
    return "\n".join(out) + "\n"


def append_space(name):
    path = os.environ.get("EGO_FAKE_SPACES")
    if not path:
        return

    def add(spaces):
        nxt = 1
        for rec in spaces:
            rid = rec.get("id")
            if isinstance(rid, int) and rid >= nxt:
                nxt = rid + 1
        spaces.append(recorded_agent_space(name, nxt))

    with_spaces(path, add)


def exec_script(script):
    path = os.environ.get("EGO_FAKE_SPACES")
    spaces = [] if not path else None
    err = None

    def run(cur):
        nonlocal err
        host = Host(cur)
        env = {
            "listTaskSpaces": host.listTaskSpaces,
            "taskSpace": host.taskSpace,
            "js_typeof": js_typeof,
            "JSError": JSError,
            "object_freeze": object_freeze,
            "console": Box({"log": console_log}),
        }
        try:
            exec(compile(js_to_py(script), "<ego-cleanup>", "exec"), env, env)
        except JSError as e:
            err = e

    if path:
        with_spaces(path, run)
    else:
        run(spaces)
    if err is not None:
        print(str(err), file=sys.stderr)
        raise SystemExit(1)


def main():
    if len(sys.argv) < 2:
        raise SystemExit(2)
    cmd = sys.argv[1]
    if cmd == "append":
        if len(sys.argv) != 3:
            raise SystemExit(2)
        append_space(sys.argv[2])
        return
    if cmd == "exec":
        exec_script(sys.stdin.read())
        return
    raise SystemExit(2)


if __name__ == "__main__":
    main()
