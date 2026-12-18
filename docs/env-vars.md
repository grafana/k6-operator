# Environment variables

There are some tricky scenarios that can come up when trying to pass environment variables to k6-operator tests, esp. when archives are involved. Let's describe them.

Assuming I have a `test.js` with the following options:

```js
const VUS = __ENV.TEST_VUS || 10000;

export const options = {
    vus: VUS,
    duration: '300s',
    setupTimeout: '600s'
};
```

Firstly, it is a recommended practice to set the default value of environment variable definition as here:
```js
const VUS = __ENV.TEST_VUS || 10000;
```

This way, the script won't break even if there are changes in the setup.

Within k6-operator context, there are several ways the `TEST_VUS` can be configured for `test.js`. Let's look into some of them.

## ConfigMap with `test.js`

ConfigMap `env-test` contains a `test.js` file. TestRun definition:

```yaml
apiVersion: k6.io/v1alpha1
kind: TestRun
metadata:
  name: k6-sample
spec:
  parallelism: 2
  script:
    configMap:
      name: "env-test"
      file: "test.js"
  runner:
    env:
      - name: TEST_VUS
        value: "42"
```

In this case, there will be 42 VUs in total, equally split between 2 runners. This can be confirmed with [k6 execution API](https://grafana.com/docs/k6/latest/javascript-api/k6-execution/).

## ConfigMap has `archive.tar` with system env vars

`archive.tar` was created with the following command:

```bash
TEST_VUS=4 k6 archive --include-system-env-vars test.js
```

ConfigMap `env-test` contains `archive.tar`. TestRun definition:

```yaml
apiVersion: k6.io/v1alpha1
kind: TestRun
metadata:
  name: k6-sample
spec:
  parallelism: 2
  script:
    configMap:
      name: "env-test"
      file: "archive.tar"
  runner:
    env:
      - name: TEST_VUS
        value: "42"
```

In this case, there will be 4 VUs in total, split between 2 runners, and at the same time `TEST_VUS` env variable inside the script will be equal to 42.

## `ConfigMap` has `archive.tar` without system env vars

`archive.tar` was created with the following command:

```bash
TEST_VUS=4 k6 archive test.js
```

ConfigMap `env-test` and TestRun `k6-sample` are as in previous case. Then there will be 10000 VUs in total, split between 2 runners. And `TEST_VUS` inside the script will be 42 again.

# Conclusion

This is not fully k6-operator defined behaviour: the operator only passes the env vars to the pods. But if one uses `k6 archive` to create a script, the VUs will be defined at that step. This difference between configuration for `k6 archive` and `k6 run` is described in the docs [here](https://grafana.com/docs/k6/latest/misc/archive/#contents-of-an-archive-file) and [here](https://grafana.com/docs/k6/latest/using-k6/environment-variables/).

# Reserved environment variables

## `INSTANCE_ID`

k6-operator sets `INSTANCE_ID` on each **runner** to the index of that runner,
numbered `1` to `parallelism`. It is not set on the initializer, which only runs
the init context and does not run the test; `--summary-export` is not passed to
the initializer's `k6 archive` call.

With `.spec.arguments`, use `$(INSTANCE_ID)` only in `--summary-export`. In any
other argument the reference also reaches the initializer, where it is not
defined, and the TestRun fails at initialization. If you need it elsewhere, use
`.spec.args` or define `INSTANCE_ID` in `initializer.env`.

Because it is a real container environment variable, Kubernetes expands a
`$(INSTANCE_ID)` reference in `arguments` or `args` before k6 starts. That makes it
usable to give each runner its own output file:

```yaml
apiVersion: k6.io/v1alpha1
kind: TestRun
metadata:
  name: k6-sample
spec:
  parallelism: 2
  script:
    configMap:
      name: "env-test"
      file: "test.js"
  arguments: --summary-export /summaries/summary-$(INSTANCE_ID).json
```

The same works with the `args` list form:

```yaml
spec:
  parallelism: 2
  args:
    - "--summary-export"
    - "/summaries/summary-$(INSTANCE_ID).json"
```

Either way, runner 1 writes `summary-1.json` and runner 2 writes `summary-2.json`.
Without `$(INSTANCE_ID)`, both runners write the same path and the second one
overwrites the first.

Use the `$(VAR)` form: it is the one Kubernetes expands in a container command.

If you define `INSTANCE_ID` yourself in `runner.env`, your value wins: the operator
adds its own entry before yours, and Kubernetes uses the last entry for a repeated
name. Note that this does not apply to `runner.envFrom`: a value supplied through a
ConfigMap or Secret is overridden by the operator's entry, because Kubernetes gives
`env` precedence over `envFrom`. Define `INSTANCE_ID` in `runner.env` to keep your
own value.

Since `k6 run` exposes the container environment to the script, the value is also
readable in the test itself as `__ENV.INSTANCE_ID`, which is useful for tagging
metrics per instance.
