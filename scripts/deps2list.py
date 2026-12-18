#!/usr/bin/env python3
"""Turn the output of `gclient flatten` into lists for the mirror tools.

Reads the CIPD packages from the flattened DEPS, keeps those whose condition
holds for the given settings, expands ${{platform}} and prints one
"<package> <version>" line per package. A line whose name came from expanding
${{platform}} ends with "optional": for some platforms such a package does not
exist, and `cipd-meta-warmup` then reports it as unavailable, not as a failure.

    gclient flatten > flat.deps
    scripts/deps2list.py flat.deps --platform linux-amd64 \
        --set checkout_linux=true --set checkout_android=false > packages.txt

With --gcs-out the GCS dependencies are written to a second file, one
"bucket/object#generation sha256=HEX size=N" line per object, which is the
format of `gcs-mirror -list` and `cipd-meta-warmup -gcs-list`. A dependency
with `dep_type: gcs` carries its generation and pins. `gclient flatten` prints
GCS dependencies as `"url": "gs://bucket/object"` only, and then the line is
just "bucket/object":

    scripts/deps2list.py flat.deps --platform linux-amd64 \
        --gcs-out gcs-objects.txt > packages.txt

The file is parsed with the ast module and never executed.
"""
import argparse
import ast
import re
import sys

MACRO = re.compile(r"\$\{\{([^}]*)\}\}")


def evaluate(node, env):
    """Evaluates the small subset of Python that DEPS files use."""
    if isinstance(node, ast.Constant):
        return node.value
    if isinstance(node, ast.Dict):
        return {evaluate(k, env): evaluate(v, env) for k, v in zip(node.keys, node.values)}
    if isinstance(node, (ast.List, ast.Tuple)):
        return [evaluate(e, env) for e in node.elts]
    if isinstance(node, ast.Name):
        if node.id in env:
            return env[node.id]
        raise KeyError(node.id)
    if isinstance(node, ast.Call) and isinstance(node.func, ast.Name) and node.func.id in ("Var", "Str"):
        if len(node.args) != 1 or node.keywords:
            raise ValueError("unsupported %s() call" % node.func.id)
        value = evaluate(node.args[0], env)
        # Var("x") looks the variable up; Str("x") is gclient's marker for a
        # plain string and just returns it.
        return env[value] if node.func.id == "Var" else value
    if isinstance(node, ast.BinOp) and isinstance(node.op, ast.Add):
        return evaluate(node.left, env) + evaluate(node.right, env)
    if isinstance(node, ast.BoolOp):
        values = (evaluate(v, env) for v in node.values)
        return all(values) if isinstance(node.op, ast.And) else any(values)
    if isinstance(node, ast.UnaryOp) and isinstance(node.op, ast.Not):
        return not evaluate(node.operand, env)
    if isinstance(node, ast.Compare) and len(node.ops) == 1:
        left, right = evaluate(node.left, env), evaluate(node.comparators[0], env)
        op = node.ops[0]
        if isinstance(op, ast.Eq):
            return left == right
        if isinstance(op, ast.NotEq):
            return left != right
        if isinstance(op, ast.In):
            return left in right
        if isinstance(op, ast.NotIn):
            return left not in right
    raise ValueError("unsupported expression: " + ast.dump(node)[:80])


def condition(expr, env):
    return bool(evaluate(ast.parse(expr, mode="eval").body, env))


def expand(name, platforms):
    macros = set(MACRO.findall(name))
    if not macros:
        return [name]
    out = []
    for platform in platforms:
        os_name, _, arch = platform.partition("-")
        values = {"platform": platform, "os": os_name, "arch": arch}
        unknown = macros - values.keys()
        if unknown:
            raise ValueError("unsupported macro %s in %s" % (sorted(unknown), name))
        out.append(MACRO.sub(lambda m: values[m.group(1)], name))
    return out


def main():
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("deps", help="file produced by `gclient flatten`")
    ap.add_argument("--platform", action="append", required=True,
                    help="CIPD platform to expand ${{platform}} to, e.g. linux-amd64 (repeatable)")
    ap.add_argument("--set", action="append", default=[], metavar="NAME=VALUE",
                    help="override a variable, e.g. checkout_android=true (repeatable)")
    ap.add_argument("--gcs-out", metavar="FILE",
                    help="also write the `dep_type: gcs` objects to FILE (the CIPD list still goes to stdout)")
    args = ap.parse_args()

    with open(args.deps) as f:
        tree = ast.parse(f.read())
    assigned = {}
    for stmt in tree.body:
        if isinstance(stmt, ast.Assign) and len(stmt.targets) == 1 and isinstance(stmt.targets[0], ast.Name):
            assigned[stmt.targets[0].id] = stmt.value

    env = {}
    if "vars" in assigned:
        # Variables may refer to each other through Var(); resolve lazily.
        raw = {}
        for k, v in zip(assigned["vars"].keys, assigned["vars"].values):
            raw[evaluate(k, {})] = v
        failed = {}
        for _ in range(len(raw) + 1):
            for k, v in raw.items():
                try:
                    env[k] = evaluate(v, env)
                    failed.pop(k, None)
                except KeyError:
                    pass
                except ValueError as e:
                    failed[k] = e
        for k, e in sorted(failed.items()):
            sys.stderr.write("warning: variable %s skipped: %s\n" % (k, e))
    for item in args.set:
        name, _, value = item.partition("=")
        env[name] = {"true": True, "false": False}.get(value.lower(), value)

    if "deps" not in assigned:
        sys.exit("no deps = {...} in " + args.deps)
    try:
        deps = evaluate(assigned["deps"], env)
    except KeyError as e:
        sys.exit("unknown variable %s: pass it with --set %s=..." % (e, e.args[0]))

    lines, gcs_lines, skipped = set(), set(), 0

    def holds(path, cond):
        if not cond:
            return True
        try:
            return condition(cond, env)
        except KeyError as e:
            sys.exit("%s: condition %r uses unknown variable %s: pass --set %s=..." % (path, cond, e, e.args[0]))

    for path, dep in deps.items():
        if not isinstance(dep, dict):
            continue
        kind = dep.get("dep_type")
        url = dep.get("url") if isinstance(dep.get("url"), str) else ""
        if kind is None and url.startswith("gs://"):
            # `gclient flatten` prints a GCS dependency as a plain url, without
            # its bucket, objects and pins.
            kind = "gcs-url"
        if kind not in ("cipd", "gcs", "gcs-url"):
            continue
        if not holds(path, dep.get("condition")):
            skipped += 1
            continue
        if kind == "cipd":
            for pkg in dep.get("packages", []):
                # A name built from ${{platform}} may not exist for every
                # platform (there is no Android SDK for Windows): such a line is
                # marked "optional", and a package that is not published is
                # not an error for the warm-up.
                templated = bool(MACRO.search(pkg["package"]))
                for name in expand(pkg["package"], args.platform):
                    lines.add("%s %s%s" % (name, pkg["version"], " optional" if templated else ""))
            continue
        if kind == "gcs-url":
            bucket, _, name = url[len("gs://"):].partition("/")
            if not bucket or not name:
                sys.exit("%s: cannot read the gcs url %r" % (path, url))
            gcs_lines.add("%s/%s" % (bucket, name))
            continue
        bucket = dep.get("bucket")
        if not bucket:
            sys.exit("%s: a gcs dependency without a bucket" % path)
        for obj in dep.get("objects", []):
            if not holds(path, obj.get("condition")):
                skipped += 1
                continue
            line = "%s/%s" % (bucket, obj["object_name"])
            if obj.get("generation") not in (None, ""):
                line += "#%s" % obj["generation"]
            if obj.get("sha256sum"):
                line += " sha256=%s" % obj["sha256sum"]
            if obj.get("size_bytes"):
                line += " size=%s" % obj["size_bytes"]
            gcs_lines.add(line)

    for line in sorted(lines):
        print(line)
    if args.gcs_out:
        with open(args.gcs_out, "w") as f:
            for line in sorted(gcs_lines):
                f.write(line + "\n")
    sys.stderr.write("%d packages and %d gcs objects listed, %d dependencies skipped by condition\n"
                     % (len(lines), len(gcs_lines), skipped))


if __name__ == "__main__":
    main()
