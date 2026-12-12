#!/usr/bin/env ruby
# frozen_string_literal: true

# Tests for the Helm chart in deploy/k8s/llm-gateway (rendered with `helm template`, no
# cluster), the plain CloudNativePG manifests in deploy/k8s/postgres and the cert-manager and
# Traefik manifests in deploy/k8s/cert-manager and deploy/k8s/traefik.
# Needs: helm on PATH (or HELM), Ruby with its bundled YAML library (Psych). Ruby rather than
# Python because Python has no YAML parser without a third-party package.
# Written for Ruby 2.6 (macOS system Ruby) and later.

require "open3"
require "uri"
require "yaml"

HELM = ENV.fetch("HELM", "helm")
ROOT = File.expand_path("../..", __dir__)
CHART = File.join(ROOT, "deploy/k8s/llm-gateway")
POSTGRES = File.join(ROOT, "deploy/k8s/postgres")
# Same default as K8S_VERSION in the Makefile.
KUBE_VERSION = ENV.fetch("K8S_VERSION", "1.36.7")
TAG = "abc123def456"

class Failure < StandardError; end

def assert(cond, msg)
  raise Failure, msg unless cond
end

def assert_eq(got, want, what)
  return if got == want

  raise Failure, "#{what}: got #{got.inspect}, want #{want.inspect}"
end

# Rendered chart: the list of objects `helm template` printed.
class Manifest
  attr_reader :docs

  def initialize(docs)
    @docs = docs
  end

  def all(kind)
    docs.select { |d| d["kind"] == kind }
  end

  def maybe(kind, name)
    docs.find { |d| d["kind"] == kind && d.dig("metadata", "name") == name }
  end

  def find(kind, name)
    maybe(kind, name) || raise(Failure, "no #{kind} #{name}; have #{names.join(', ')}")
  end

  def names
    docs.map { |d| "#{d['kind']}/#{d.dig('metadata', 'name')}" }
  end

  # Deployments and Jobs: [object, pod spec].
  def workloads
    (all("Deployment") + all("Job")).map { |d| [d, d.dig("spec", "template", "spec")] }
  end

  def config(name)
    find("ConfigMap", name)["data"]
  end
end

# helm template with --set key=value per entry; a nil value leaves the key at its default.
def helm_template(sets, release: "llm-gateway", kube_version: KUBE_VERSION)
  args = [HELM, "template", release, CHART, "--kube-version", kube_version]
  sets.each { |k, v| args += ["--set", "#{k}=#{v}"] unless v.nil? }
  Open3.capture3(*args)
end

# Renders with image.tag=TAG unless sets overrides it; fails the test if helm fails.
def render(sets = {}, release: "llm-gateway")
  out, err, status = helm_template({ "image.tag" => TAG }.merge(sets), release: release)
  raise Failure, "helm template failed: #{err.strip}" unless status.success?

  Manifest.new(YAML.load_stream(out).compact)
end

def container(pod_spec, name)
  pod_spec["containers"].find { |c| c["name"] == name } ||
    raise(Failure, "no container #{name}")
end

def env_var(container, name)
  (container["env"] || []).find { |e| e["name"] == name } ||
    raise(Failure, "container #{container['name']}: no env #{name}")
end

def pod_spec(manifest, kind, name)
  manifest.find(kind, name).dig("spec", "template", "spec")
end

$failures = 0

def test(name)
  yield
  puts "ok    #{name}"
rescue Failure => e
  puts "FAIL  #{name}"
  e.message.each_line { |line| puts "      #{line.chomp}" }
  $failures += 1
end

# 1. Gateway grace period = shutdown delay + max deadline + 15, and the ConfigMap durations
#    come from the same values.
[
  ["defaults", {}, 80, "60s", "5s"],
  ["deadline 120, no delay", { "gateway.maxDeadlineSeconds" => 120, "gateway.shutdownDelaySeconds" => 0 },
   135, "120s", "0s"],
  ["smallest allowed values", { "gateway.maxDeadlineSeconds" => 1, "gateway.shutdownDelaySeconds" => 0 },
   16, "1s", "0s"],
].each do |name, sets, grace, deadline, delay|
  test("gateway grace period: #{name}") do
    m = render(sets)
    spec = pod_spec(m, "Deployment", "llm-gateway-gateway")
    assert_eq(spec["terminationGracePeriodSeconds"], grace, "terminationGracePeriodSeconds")
    cm = m.config("llm-gateway-gateway")
    assert_eq(cm["GATEWAY_MAX_DEADLINE"], deadline, "GATEWAY_MAX_DEADLINE")
    assert_eq(cm["GATEWAY_SHUTDOWN_DELAY"], delay, "GATEWAY_SHUTDOWN_DELAY")
  end
end

# 2. go-api grace period = preStop 5 + drain + flush + 5.
[
  ["defaults", {}, 40, "15s"],
  ["timeout 30", { "goApi.shutdownTimeoutSeconds" => 30 }, 70, "30s"],
  ["smallest allowed timeout", { "goApi.shutdownTimeoutSeconds" => 1 }, 12, "1s"],
].each do |name, sets, grace, timeout|
  test("go-api grace period: #{name}") do
    m = render(sets)
    spec = pod_spec(m, "Deployment", "llm-gateway-go-api")
    assert_eq(spec["terminationGracePeriodSeconds"], grace, "terminationGracePeriodSeconds")
    assert_eq(m.config("llm-gateway-go-api")["GO_API_SHUTDOWN_TIMEOUT"], timeout, "GO_API_SHUTDOWN_TIMEOUT")
  end
end

# 3. Invalid values stop the render with a message that names the value.
[
  ["image.tag left at its default", { "image.tag" => nil }, "image.tag is required"],
  ["image.tag empty", { "image.tag" => "" }, "image.tag is required"],
  ["negative shutdown delay", { "image.tag" => TAG, "gateway.shutdownDelaySeconds" => -1 },
   "gateway.shutdownDelaySeconds must be 0 or more"],
  ["zero max deadline", { "image.tag" => TAG, "gateway.maxDeadlineSeconds" => 0 },
   "gateway.maxDeadlineSeconds must be 1 or more"],
  ["negative max deadline", { "image.tag" => TAG, "gateway.maxDeadlineSeconds" => -5 },
   "gateway.maxDeadlineSeconds must be 1 or more"],
  ["zero go-api shutdown timeout", { "image.tag" => TAG, "goApi.shutdownTimeoutSeconds" => 0 },
   "goApi.shutdownTimeoutSeconds must be 1 or more"],
  ["negative worker shutdown timeout", { "image.tag" => TAG, "aiWorker.shutdownTimeoutSeconds" => -1 },
   "aiWorker.shutdownTimeoutSeconds must be 0 or more"],
  ["empty database CA Secret", { "image.tag" => TAG, "database.caSecret" => "" },
   "database.caSecret is required"],
  ["empty gateway service token Secret", { "image.tag" => TAG, "gateway.serviceTokenSecret" => "" },
   "gateway.serviceTokenSecret is required"],
].each do |name, sets, message|
  test("render fails: #{name}") do
    _, err, status = helm_template(sets)
    assert(!status.success?, "helm template succeeded, want failure")
    assert(err.include?(message), "stderr lacks #{message.inspect}:\n#{err.strip}")
  end
end

test("render fails: Kubernetes older than Chart.yaml kubeVersion") do
  _, err, status = helm_template({ "image.tag" => TAG }, kube_version: "1.34.0")
  assert(!status.success?, "helm template succeeded on 1.34.0, want failure")
  assert(err.include?("chart requires kubeVersion"), "stderr lacks the kubeVersion error:\n#{err.strip}")
end

# 4. Migrations: a pre-install/pre-upgrade hook that runs as migrator over app, ai, gateway.
test("migrations job is a hook with the migrator secret and the schema loop") do
  m = render
  job = m.find("Job", "llm-gateway-migrations")
  ann = job.dig("metadata", "annotations") || {}
  assert_eq(ann["helm.sh/hook"], "pre-install,pre-upgrade", "helm.sh/hook")
  assert_eq(ann["helm.sh/hook-delete-policy"], "before-hook-creation,hook-succeeded", "hook-delete-policy")
  spec = job.dig("spec", "template", "spec")
  assert_eq(spec["restartPolicy"], "Never", "restartPolicy")
  c = container(spec, "migrate")
  assert_eq(c["image"], "llm-gateway-migrations:#{TAG}", "image")
  assert_eq(env_var(c, "PGPASSWORD")["valueFrom"],
            { "secretKeyRef" => { "name" => "llm-gateway-db-migrator", "key" => "password" } }, "PGPASSWORD")
  script = (c["command"] + c["args"]).join("\n")
  assert(script.include?("for schema in app ai gateway"), "no 'app ai gateway' loop in:\n#{script}")
  assert(!script.include?("PGPASSWORD") && !script.match?(/migrator:[^@]*@/), "password in the URL:\n#{script}")
end

# The URL the migrations loop builds for one schema, with the Job's env filled in as the shell
# would; a variable without a literal env value fails the test.
def migrations_url(container, schema)
  script = (container["command"] + container["args"]).join("\n")
  template = script[%r{"(postgres://[^"]+)"}, 1] || raise(Failure, "no postgres:// URL in:\n#{script}")
  url = template.gsub(/\$\{(\w+)\}|\$(\w+)/) do
    var = Regexp.last_match(1) || Regexp.last_match(2)
    next schema if var == "schema"

    env_var(container, var)["value"] || raise(Failure, "env #{var} has no literal value")
  end
  URI.parse(url)
end

CA_DIR = "/etc/postgres-ca"
CA_FILE = "#{CA_DIR}/ca.crt"

# Database settings shared by the gateway and the migrations Job: defaults, then overrides.
DB_CASES = [
  ["defaults", {}, "llm-gateway-db-rw", 5432, "llm_gateway", "verify-full", "llm-gateway-db-migrator"],
  ["custom database", { "database.host" => "pg.example", "database.port" => 6543, "database.name" => "other",
                        "database.sslmode" => "require", "database.secrets.migrator" => "my-migrator" },
   "pg.example", 6543, "other", "require", "my-migrator"],
].freeze

DB_CASES.each do |name, sets, host, port, db, sslmode, secret|
  test("migrations job database URL: #{name}") do
    c = container(pod_spec(render(sets), "Job", "llm-gateway-migrations"), "migrate")
    url = migrations_url(c, "ai")
    assert_eq([url.scheme, url.user, url.host, url.port], ["postgres", "migrator", host, port], "URL")
    assert(url.password.nil?, "URL carries a password")
    query = URI.decode_www_form(url.query).to_h
    assert_eq(query["sslmode"], sslmode, "URL sslmode")
    assert_eq(query["sslrootcert"], CA_FILE, "URL sslrootcert")
    assert_eq(query["search_path"], "public", "URL search_path")
    assert_eq(query["x-migrations-table"], "schema_migrations_ai", "URL x-migrations-table")
    assert_eq(env_var(c, "PGDATABASE")["value"], db, "PGDATABASE")
    assert_eq(env_var(c, "PGPASSWORD").dig("valueFrom", "secretKeyRef", "name"), secret, "PGPASSWORD secret")
  end
end

# 5. Hardening on every pod and container.
test("every pod and container is hardened, with a memory limit and no CPU limit") do
  m = render
  workloads = m.workloads
  assert_eq(workloads.map { |d, _| "#{d['kind']}/#{d.dig('metadata', 'name')}" }.sort,
            %w[Deployment/llm-gateway-ai-service Deployment/llm-gateway-ai-worker Deployment/llm-gateway-gateway
               Deployment/llm-gateway-go-api Job/llm-gateway-migrations], "workloads")
  workloads.each do |d, spec|
    where = "#{d['kind']}/#{d.dig('metadata', 'name')}"
    sc = spec["securityContext"] || {}
    assert_eq(sc["runAsNonRoot"], true, "#{where} runAsNonRoot")
    assert_eq(sc["runAsUser"], 10_001, "#{where} runAsUser")
    assert_eq(sc.dig("seccompProfile", "type"), "RuntimeDefault", "#{where} seccompProfile")
    assert_eq(spec["automountServiceAccountToken"], false, "#{where} automountServiceAccountToken")
    containers = (spec["initContainers"] || []) + spec["containers"]
    assert(!containers.empty?, "#{where}: no containers")
    containers.each do |c|
      cw = "#{where} container #{c['name']}"
      csc = c["securityContext"] || {}
      assert_eq(csc["readOnlyRootFilesystem"], true, "#{cw} readOnlyRootFilesystem")
      assert_eq(csc["allowPrivilegeEscalation"], false, "#{cw} allowPrivilegeEscalation")
      assert_eq(csc.dig("capabilities", "drop"), ["ALL"], "#{cw} capabilities.drop")
      limits = c.dig("resources", "limits") || {}
      assert(!limits["memory"].to_s.empty?, "#{cw}: no memory limit")
      assert(!limits.key?("cpu"), "#{cw}: has a CPU limit #{limits['cpu'].inspect}")
    end
  end
end

# 6. Image references: prefix + llm-gateway-<service>:<tag>.
[
  ["no prefix", {}, ""],
  ["registry prefix", { "image.prefix" => "ghcr.io/o/" }, "ghcr.io/o/"],
  # Added: `make k8s-images` tags with a 12-digit commit abbreviation, which can be all digits;
  # --set then passes an integer (the runbook deploys with --set image.tag=<tag>).
  ["all-digit commit tag", { "image.tag" => "123456789012" }, "", "123456789012"],
].each do |name, sets, prefix, tag = TAG|
  test("images: #{name}") do
    m = render(sets.merge("image.pullPolicy" => "Always"))
    {
      %w[Deployment llm-gateway-gateway gateway] => "gateway",
      %w[Deployment llm-gateway-go-api go-api] => "go-api",
      %w[Deployment llm-gateway-ai-service ai-service] => "ai-service",
      %w[Deployment llm-gateway-ai-worker ai-worker] => "ai-service",
      %w[Job llm-gateway-migrations migrate] => "migrations",
    }.each do |(kind, obj, cname), svc|
      c = container(pod_spec(m, kind, obj), cname)
      assert_eq(c["image"], "#{prefix}llm-gateway-#{svc}:#{tag}", "#{obj} image")
      assert_eq(c["imagePullPolicy"], "Always", "#{obj} imagePullPolicy")
    end
  end
end

# 7. Gateway Deployment.
test("gateway: replicas, rollout, probes and database secret") do
  m = render
  dep = m.find("Deployment", "llm-gateway-gateway")
  assert_eq(dep.dig("spec", "replicas"), 2, "replicas")
  assert_eq(dep.dig("spec", "strategy", "rollingUpdate"), { "maxSurge" => 1, "maxUnavailable" => 0 },
            "rollingUpdate")
  c = container(dep.dig("spec", "template", "spec"), "gateway")
  internal = (c["ports"] || []).find { |p| p["name"] == "internal" }
  assert_eq(internal && internal["containerPort"], 8081, "internal containerPort")
  assert_eq(c.dig("readinessProbe", "httpGet"), { "path" => "/internal/health/ready", "port" => "internal" },
            "readinessProbe")
  assert_eq(c.dig("livenessProbe", "httpGet"), { "path" => "/internal/health/live", "port" => "internal" },
            "livenessProbe")
  assert_eq(env_var(c, "PGPASSWORD")["valueFrom"],
            { "secretKeyRef" => { "name" => "llm-gateway-db-gateway-service", "key" => "password" } }, "PGPASSWORD")
  assert_eq(env_var(c, "GATEWAY_SERVICE_TOKEN")["valueFrom"],
            { "secretKeyRef" => { "name" => "llm-gateway-service-token", "key" => "token" } }, "GATEWAY_SERVICE_TOKEN")
  assert_eq(c.dig("envFrom", 0, "configMapRef", "name"), "llm-gateway-gateway", "envFrom ConfigMap")
  cm = m.config("llm-gateway-gateway")
  assert_eq(cm["GATEWAY_EMBEDDING_DIMENSIONS"], "768", "GATEWAY_EMBEDDING_DIMENSIONS")
  assert_eq(cm["GATEWAY_EMBEDDING_MAX_BATCH_SIZE"], "64", "GATEWAY_EMBEDDING_MAX_BATCH_SIZE")
  assert(!cm.key?("GATEWAY_EMBEDDING_MODEL"), "GATEWAY_EMBEDDING_MODEL set when value is empty")
end

test("gateway: internal chat models are set only when their values are not empty") do
  cm = render.config("llm-gateway-gateway")
  assert(!cm.key?("GATEWAY_CONDENSE_MODEL"), "GATEWAY_CONDENSE_MODEL set when value is empty")
  assert(!cm.key?("GATEWAY_GENERATE_MODEL"), "GATEWAY_GENERATE_MODEL set when value is empty")

  cm = render({ "gateway.condenseModel" => "small", "gateway.generateModel" => "large" }).config("llm-gateway-gateway")
  assert_eq(cm["GATEWAY_CONDENSE_MODEL"], "small", "GATEWAY_CONDENSE_MODEL")
  assert_eq(cm["GATEWAY_GENERATE_MODEL"], "large", "GATEWAY_GENERATE_MODEL")
end

# LGW-56: Claude is off by default; the key comes only from a Secret, never from the chart.
test("gateway: Claude API key and base URL are absent by default") do
  m = render
  c = container(pod_spec(m, "Deployment", "llm-gateway-gateway"), "gateway")
  assert((c["env"] || []).none? { |e| e["name"] == "GATEWAY_ANTHROPIC_API_KEY" },
         "GATEWAY_ANTHROPIC_API_KEY set without gateway.anthropic.apiKeySecret")
  cm = m.config("llm-gateway-gateway")
  assert(!cm.key?("GATEWAY_ANTHROPIC_API_KEY"), "the ConfigMap carries GATEWAY_ANTHROPIC_API_KEY")
  assert(!cm.key?("GATEWAY_ANTHROPIC_BASE_URL"), "GATEWAY_ANTHROPIC_BASE_URL set when value is empty")
  assert(m.names.none? { |n| n.include?("mock-claude") }, "the chart renders a mock Claude: #{m.names.join(', ')}")
end

test("gateway: Claude API key from its Secret and base URL when set") do
  m = render({ "gateway.anthropic.apiKeySecret" => "llm-gateway-anthropic",
               "gateway.anthropic.baseURL" => "https://claude.example.test" })
  c = container(pod_spec(m, "Deployment", "llm-gateway-gateway"), "gateway")
  assert_eq(env_var(c, "GATEWAY_ANTHROPIC_API_KEY")["valueFrom"],
            { "secretKeyRef" => { "name" => "llm-gateway-anthropic", "key" => "api-key" } },
            "GATEWAY_ANTHROPIC_API_KEY")
  assert(!env_var(c, "GATEWAY_ANTHROPIC_API_KEY").key?("value"), "GATEWAY_ANTHROPIC_API_KEY has a literal value")
  cm = m.config("llm-gateway-gateway")
  assert_eq(cm["GATEWAY_ANTHROPIC_BASE_URL"], "https://claude.example.test", "GATEWAY_ANTHROPIC_BASE_URL")
  assert(!cm.key?("GATEWAY_ANTHROPIC_API_KEY"), "the ConfigMap carries GATEWAY_ANTHROPIC_API_KEY")
end

DB_CASES.each do |name, sets, host, port, db, sslmode, _|
  test("gateway database settings: #{name}") do
    cm = render(sets).config("llm-gateway-gateway")
    assert_eq(cm["GATEWAY_POSTGRES_ADDR"], "#{host}:#{port}", "GATEWAY_POSTGRES_ADDR")
    url = URI.parse(cm["GATEWAY_DATABASE_URL"])
    assert_eq([url.scheme, url.host, url.port, url.path], ["postgres", host, port, "/#{db}"], "GATEWAY_DATABASE_URL")
    assert_eq(url.user, "gateway_service", "DSN user")
    assert(url.password.nil?, "DSN carries a password")
    query = URI.decode_www_form(url.query).to_h
    assert_eq(query["sslmode"], sslmode, "DSN sslmode")
    assert_eq(query["sslrootcert"], CA_FILE, "DSN sslrootcert")
  end
end

# Database CA: the CNPG <cluster>-ca Secret also holds the CA's private key (ca.key), so only
# ca.crt may reach a pod, and only the pods that open SQL connections get it.
[
  ["default Secret", {}, "llm-gateway-db-ca"],
  ["custom Secret", { "database.caSecret" => "my-ca" }, "my-ca"],
].each do |name, sets, ca_secret|
  test("database CA volume: #{name}") do
    m = render(sets)
    sql = { "Deployment/llm-gateway-gateway" => "gateway", "Deployment/llm-gateway-ai-worker" => "ai-worker",
            "Job/llm-gateway-migrations" => "migrate" }
    seen = []
    m.workloads.each do |d, spec|
      where = "#{d['kind']}/#{d.dig('metadata', 'name')}"
      volumes = spec["volumes"] || []
      # No volume may project a whole Secret, or any key but ca.crt.
      volumes.each do |v|
        sources = [v["secret"]] + (v.dig("projected", "sources") || []).map { |src| src["secret"] }
        sources.compact.each do |sec|
          keys = (sec["items"] || []).map { |i| i["key"] }
          assert_eq(keys, ["ca.crt"], "#{where} volume #{v['name']}: Secret keys")
        end
      end
      mounting = ((spec["initContainers"] || []) + spec["containers"]).select do |c|
        (c["volumeMounts"] || []).any? { |vm| vm["name"] == "postgres-ca" }
      end
      ca = volumes.find { |v| v["name"] == "postgres-ca" }
      unless sql.key?(where)
        assert(ca.nil? && mounting.empty?, "#{where} has the database CA but opens no SQL connection")
        next
      end
      seen << where
      assert(ca, "#{where}: no postgres-ca volume")
      assert_eq(ca.dig("secret", "secretName"), ca_secret, "#{where} CA secretName")
      assert_eq(ca.dig("secret", "items"), [{ "key" => "ca.crt", "path" => "ca.crt" }], "#{where} CA items")
      assert_eq(mounting.map { |c| c["name"] }, [sql[where]], "#{where}: containers mounting the CA")
      mounts = mounting.first["volumeMounts"].select { |vm| vm["name"] == "postgres-ca" }
      assert_eq(mounts, [{ "name" => "postgres-ca", "mountPath" => CA_DIR, "readOnly" => true }],
                "#{where} CA mount")
      # The URL's sslrootcert is the mounted file.
      assert_eq("#{mounts.first['mountPath']}/#{ca.dig('secret', 'items', 0, 'path')}", CA_FILE,
                "#{where}: mounted CA file")
    end
    assert_eq(seen.sort, sql.keys.sort, "pods with the database CA")
  end
end

# 8. PodDisruptionBudget only with more than one gateway replica.
[
  ["2 replicas (default)", {}, true],
  ["3 replicas", { "gateway.replicas" => 3 }, true],
  ["1 replica", { "gateway.replicas" => 1 }, false],
].each do |name, sets, want|
  test("gateway PDB: #{name}") do
    m = render(sets)
    pdb = m.maybe("PodDisruptionBudget", "llm-gateway-gateway")
    assert_eq(!pdb.nil?, want, "PDB present")
    next unless pdb

    pod_labels = m.find("Deployment", "llm-gateway-gateway").dig("spec", "template", "metadata", "labels")
    selector = pdb.dig("spec", "selector", "matchLabels")
    assert(selector.all? { |k, v| pod_labels[k] == v }, "PDB selector #{selector} does not match #{pod_labels}")
    assert_eq(pdb.dig("spec", "minAvailable"), 1, "minAvailable")
  end
end

# 9. go-api and ai-service.
test("go-api and ai-service sleep 5s in preStop") do
  m = render
  [%w[llm-gateway-go-api go-api], %w[llm-gateway-ai-service ai-service]].each do |dep, cname|
    c = container(pod_spec(m, "Deployment", dep), cname)
    assert_eq(c.dig("lifecycle", "preStop", "sleep", "seconds"), 5, "#{dep} preStop sleep")
  end
end

%w[ai-service ai-worker].each do |cname|
  test("#{cname} mounts an emptyDir at /tmp") do
    spec = pod_spec(render, "Deployment", "llm-gateway-#{cname}")
    mount = (container(spec, cname)["volumeMounts"] || []).find { |v| v["mountPath"] == "/tmp" }
    assert(mount, "no volumeMount at /tmp")
    volume = (spec["volumes"] || []).find { |v| v["name"] == mount["name"] }
    assert(volume&.key?("emptyDir"), "volume #{mount['name']} is not an emptyDir: #{volume.inspect}")
  end
end

# ai-worker: the ai-service image with another command. It has no HTTP listener, so its probes
# run a command that reads the health files in /tmp.
test("ai-worker: command, rollout, probes, database secret and no Service") do
  m = render
  dep = m.find("Deployment", "llm-gateway-ai-worker")
  assert_eq(dep.dig("spec", "replicas"), 1, "replicas")
  assert_eq(dep.dig("spec", "strategy", "rollingUpdate"), { "maxSurge" => 1, "maxUnavailable" => 0 },
            "rollingUpdate")
  labels = dep.dig("spec", "template", "metadata", "labels")
  selector = dep.dig("spec", "selector", "matchLabels")
  assert(selector.all? { |k, v| labels[k] == v }, "selector #{selector} does not match #{labels}")
  c = container(dep.dig("spec", "template", "spec"), "ai-worker")
  assert_eq(c["image"], "llm-gateway-ai-service:#{TAG}", "image")
  assert_eq(c["command"], %w[python -m ai_service.worker], "command")
  assert_eq(c.dig("envFrom", 0, "configMapRef", "name"), "llm-gateway-ai-worker", "envFrom ConfigMap")
  assert_eq(env_var(c, "PGPASSWORD")["valueFrom"],
            { "secretKeyRef" => { "name" => "llm-gateway-db-ai-worker", "key" => "password" } }, "PGPASSWORD")
  { "readinessProbe" => "ready", "livenessProbe" => "live" }.each do |probe, check|
    assert_eq(c.dig(probe, "exec", "command"), ["python", "-m", "ai_service.worker.health", check], probe)
  end
  assert((c["ports"] || []).empty?, "ai-worker has ports: #{c['ports'].inspect}")
  # Neither by name nor by selector: no Service may send traffic to these pods.
  m.all("Service").each do |svc|
    sel = svc.dig("spec", "selector")
    assert(!sel.all? { |k, v| labels[k] == v }, "Service #{svc.dig('metadata', 'name')} selects ai-worker")
  end
end

DB_CASES.each do |name, sets, host, port, db, sslmode, _|
  test("ai-worker database URL: #{name}") do
    url = URI.parse(render(sets).config("llm-gateway-ai-worker")["AI_SERVICE_DATABASE_URL"])
    assert_eq([url.scheme, url.user, url.host, url.port, url.path],
              ["postgres", "ai_worker", host, port, "/#{db}"], "AI_SERVICE_DATABASE_URL")
    assert(url.password.nil?, "URL carries a password")
    query = URI.decode_www_form(url.query).to_h
    assert_eq(query["sslmode"], sslmode, "URL sslmode")
    assert_eq(query["sslrootcert"], CA_FILE, "URL sslrootcert")
  end
end

# Added: the Secret's name follows its value.
test("ai-worker: custom password Secret") do
  c = container(pod_spec(render({ "database.secrets.aiWorker" => "my-worker" }), "Deployment", "llm-gateway-ai-worker"),
                "ai-worker")
  assert_eq(env_var(c, "PGPASSWORD").dig("valueFrom", "secretKeyRef", "name"), "my-worker", "PGPASSWORD secret")
end

# The worker calls the gateway's internal listener with the gateway's own token, and its embedding
# profile follows the gateway's provider.
[
  ["defaults", {}, "llm-gateway-service-token", "mock"],
  ["custom token Secret and provider",
   { "gateway.serviceTokenSecret" => "my-token", "gateway.llmProvider" => "ollama" }, "my-token", "ollama"],
].each do |name, sets, secret, provider|
  test("ai-worker gateway settings: #{name}") do
    m = render(sets)
    c = container(pod_spec(m, "Deployment", "llm-gateway-ai-worker"), "ai-worker")
    token = env_var(c, "AI_SERVICE_GATEWAY_SERVICE_TOKEN")
    assert_eq(token["valueFrom"], { "secretKeyRef" => { "name" => secret, "key" => "token" } },
              "AI_SERVICE_GATEWAY_SERVICE_TOKEN")
    gateway = container(pod_spec(m, "Deployment", "llm-gateway-gateway"), "gateway")
    assert_eq(token["valueFrom"], env_var(gateway, "GATEWAY_SERVICE_TOKEN")["valueFrom"], "the gateway's token")
    config = m.config("llm-gateway-ai-worker")
    assert_eq(config["AI_SERVICE_GATEWAY_HOST"], "llm-gateway-gateway", "AI_SERVICE_GATEWAY_HOST")
    m.find("Service", config["AI_SERVICE_GATEWAY_HOST"])
    assert_eq(config["AI_SERVICE_GATEWAY_PORT"], "8081", "AI_SERVICE_GATEWAY_PORT")
    assert_eq(config["AI_SERVICE_EMBEDDING_PROVIDER"], provider, "AI_SERVICE_EMBEDDING_PROVIDER")
    assert_eq(m.config("llm-gateway-gateway")["LLM_PROVIDER"], provider, "the gateway's LLM_PROVIDER")
  end
end

# The pods share no document storage yet. With a documents directory the worker would claim jobs
# whose files it cannot read.
test("ai-worker: no documents directory, so it claims no jobs") do
  m = render
  c = container(pod_spec(m, "Deployment", "llm-gateway-ai-worker"), "ai-worker")
  names = m.config("llm-gateway-ai-worker").keys + (c["env"] || []).map { |e| e["name"] }
  assert(!names.include?("AI_SERVICE_DOCUMENTS_DIR"), "AI_SERVICE_DOCUMENTS_DIR is set")
end

# Grace period = claim in flight 10 + shutdownTimeoutSeconds + cancellation 10 + last write 10 + 5.
[
  ["defaults", {}, 55, "20"],
  ["timeout 120", { "aiWorker.shutdownTimeoutSeconds" => 120 }, 155, "120"],
  ["smallest allowed timeout", { "aiWorker.shutdownTimeoutSeconds" => 0 }, 35, "0"],
].each do |name, sets, grace, timeout|
  test("ai-worker grace period: #{name}") do
    m = render(sets)
    spec = pod_spec(m, "Deployment", "llm-gateway-ai-worker")
    assert_eq(spec["terminationGracePeriodSeconds"], grace, "terminationGracePeriodSeconds")
    assert_eq(m.config("llm-gateway-ai-worker")["AI_SERVICE_WORKER_SHUTDOWN_TIMEOUT_S"], timeout,
              "AI_SERVICE_WORKER_SHUTDOWN_TIMEOUT_S")
  end
end

# Both run the worker with its default shutdown timeout, so they need the same time to stop it.
test("ai-worker grace period: the Compose service has the chart's default") do
  # Only this service's lines: the YAML parser of Ruby 2.6 on macOS rejects another part of the file.
  block = File.read(File.join(ROOT, "compose.yaml"))[/^  ai-worker:\n(?:(?:    .*)?\n)+/]
  raise Failure, "compose.yaml: no service ai-worker" unless block

  worker = YAML.safe_load(block)["ai-worker"]
  grace = pod_spec(render, "Deployment", "llm-gateway-ai-worker")["terminationGracePeriodSeconds"]
  assert_eq(worker["stop_grace_period"], "#{grace}s", "stop_grace_period")
  assert(!(worker["environment"] || {}).key?("AI_SERVICE_WORKER_SHUTDOWN_TIMEOUT_S"),
         "compose.yaml sets its own shutdown timeout: compare the grace period with it")
end

# Added: a release name without the chart name gets the "<release>-llm-gateway" prefix.
[
  ["release llm-gateway", "llm-gateway", "llm-gateway"],
  ["release prod", "prod", "prod-llm-gateway"],
].each do |name, release, full|
  test("ai-service reaches the gateway Service: #{name}") do
    m = render({}, release: release)
    cm = m.config("#{full}-ai-service")
    assert_eq(cm["AI_SERVICE_GATEWAY_HOST"], "#{full}-gateway", "AI_SERVICE_GATEWAY_HOST")
    assert_eq(cm["AI_SERVICE_GATEWAY_PORT"], "8081", "AI_SERVICE_GATEWAY_PORT")
    svc = m.find("Service", cm["AI_SERVICE_GATEWAY_HOST"])
    assert(svc.dig("spec", "ports").any? { |p| p["port"] == 8081 }, "gateway Service has no port 8081")
  end
end

# Added: every Service selects its Deployment's pods, and each envFrom ConfigMap exists.
test("Services and ConfigMap references match the Deployments") do
  m = render
  %w[gateway go-api ai-service].each do |svc|
    dep = m.find("Deployment", "llm-gateway-#{svc}")
    pod_labels = dep.dig("spec", "template", "metadata", "labels")
    [dep.dig("spec", "selector", "matchLabels"), m.find("Service", "llm-gateway-#{svc}").dig("spec", "selector")]
      .each do |sel|
      assert(sel.all? { |k, v| pod_labels[k] == v }, "#{svc}: selector #{sel} does not match #{pod_labels}")
    end
    dep.dig("spec", "template", "spec", "containers").each do |c|
      (c["envFrom"] || []).each { |ref| m.find("ConfigMap", ref.dig("configMapRef", "name")) }
    end
  end
end

def ingress_backends(ing)
  ing.dig("spec", "rules", 0, "http", "paths").map do |p|
    [p["path"], p["pathType"], p.dig("backend", "service", "name"), p.dig("backend", "service", "port", "name")]
  end
end

# Object names: Kubernetes allows 63 characters (a DNS label) for Services and Jobs, and the
# chart appends up to 11 ("-ai-service", "-migrations") to the release-scoped base name.
DEFAULT_NAMES = %w[
  ConfigMap/llm-gateway-ai-service ConfigMap/llm-gateway-ai-worker ConfigMap/llm-gateway-gateway
  ConfigMap/llm-gateway-go-api
  Deployment/llm-gateway-ai-service Deployment/llm-gateway-ai-worker Deployment/llm-gateway-gateway
  Deployment/llm-gateway-go-api
  Ingress/llm-gateway Job/llm-gateway-migrations PodDisruptionBudget/llm-gateway-gateway
  Service/llm-gateway-ai-service Service/llm-gateway-gateway Service/llm-gateway-go-api
].freeze
DNS_LABEL = /\A[a-z]([-a-z0-9]*[a-z0-9])?\z/.freeze

test("object names: default release keeps the llm-gateway-* names") do
  assert_eq(render.names.sort, DEFAULT_NAMES, "names")
end

[
  ["long release", "production-europe-west-customer-integration"],
  # Added: Helm's longest release name (53), with and without the chart name in it.
  ["53-character release", "production-europe-west-customer-integration-abcdefghi"],
  ["53-character release with the chart name", "llm-gateway-#{'x' * 41}"],
].each do |name, release|
  test("object names: #{name} fits in 63 characters") do
    assert(release.length <= 53, "fixture: release #{release.length} characters")
    m = render({}, release: release)
    names = m.names
    assert_eq(names.length, DEFAULT_NAMES.length, "objects")
    assert_eq(names.uniq.length, names.length, "duplicate names: #{names.sort}")
    m.docs.each do |d|
      n = d.dig("metadata", "name")
      assert(n.length <= 63 && n.match?(DNS_LABEL), "#{d['kind']}/#{n} (#{n.length}) is not a DNS label")
    end
    # Added: the cut names still point at each other.
    ingress = m.all("Ingress").first
    full = ingress.dig("metadata", "name")
    m.find("Service", m.config("#{full}-ai-service")["AI_SERVICE_GATEWAY_HOST"])
    ingress_backends(ingress).each { |_, _, svc, _| m.find("Service", svc) }
    m.all("Deployment").each do |dep|
      dep.dig("spec", "template", "spec", "containers").each do |c|
        (c["envFrom"] || []).each { |ref| m.find("ConfigMap", ref.dig("configMapRef", "name")) }
      end
    end
  end
end

# 10. Ingress.

[
  ["release llm-gateway", "llm-gateway", "llm-gateway"],
  ["release prod", "prod", "prod-llm-gateway"],
].each do |name, release, full|
  test("ingress routes /v1 to the gateway and / to go-api: #{name}") do
    m = render({}, release: release)
    ing = m.find("Ingress", full)
    assert_eq(ing.dig("spec", "ingressClassName"), "traefik", "ingressClassName")
    assert_eq(ing.dig("spec", "rules", 0, "host"), "k3s.orb.local", "host")
    assert_eq(ingress_backends(ing).sort,
              [["/", "Prefix", "#{full}-go-api", "http"], ["/v1", "Prefix", "#{full}-gateway", "http"]], "paths")
    # Added: each backend names a Service that exists and has that port.
    ingress_backends(ing).each do |_, _, svc, port|
      assert(m.find("Service", svc).dig("spec", "ports").any? { |p| p["name"] == port },
             "Service #{svc} has no port #{port}")
    end
  end
end

# A certificate needs a name, so an any-host Ingress is only possible with TLS off.
test("ingress with an empty host matches any host") do
  ing = render({ "ingress.host" => "", "ingress.tls.enabled" => false }).find("Ingress", "llm-gateway")
  rule = ing.dig("spec", "rules", 0)
  assert(!rule.key?("host"), "rule has a host key: #{rule['host'].inspect}")
  assert_eq(ingress_backends(ing).length, 2, "paths")
  assert(!ing["spec"].key?("tls"), "spec.tls rendered: #{ing.dig('spec', 'tls').inspect}")
end

# TLS (ADR-018): cert-manager's ingress-shim issues the certificate named in spec.tls, signed by
# the ClusterIssuer in the annotation, with the key usages in the usages annotation.
ISSUER_ANNOTATION = "cert-manager.io/cluster-issuer"
USAGES_ANNOTATION = "cert-manager.io/usages"
USAGES = "digital signature,key encipherment,server auth"

# The usages annotation as a list. Apple's verifier (macOS curl, Safari) rejects a server
# certificate without the serverAuth extended key usage, which ingress-shim leaves out by default.
def usages(ing)
  value = ing.dig("metadata", "annotations", USAGES_ANNOTATION)
  assert(value.is_a?(String), "#{USAGES_ANNOTATION} is not a string: #{value.inspect}")
  value.split(",").map(&:strip)
end

def assert_no_cert_manager_annotations(ing)
  ann = ing.dig("metadata", "annotations") || {}
  [ISSUER_ANNOTATION, USAGES_ANNOTATION].each do |key|
    assert(!ann.key?(key), "#{key} rendered: #{ann[key].inspect}")
  end
  assert(!ing["metadata"].key?("annotations"), "annotations rendered: #{ann.inspect}")
end

[
  ["defaults", {}, "llm-gateway", "llm-gateway", "llm-gateway-local-ca", "llm-gateway-tls"],
  ["release prod", {}, "prod", "prod-llm-gateway", "llm-gateway-local-ca", "prod-llm-gateway-tls"],
  ["custom secretName", { "ingress.tls.secretName" => "my-cert" }, "llm-gateway", "llm-gateway",
   "llm-gateway-local-ca", "my-cert"],
  # Added: another issuer (Phase 3 names an ACME one) reaches the annotation unchanged.
  ["custom clusterIssuer", { "ingress.tls.clusterIssuer" => "letsencrypt" }, "llm-gateway", "llm-gateway",
   "letsencrypt", "llm-gateway-tls"],
  # Added: the certificate follows a custom host.
  ["custom host", { "ingress.host" => "gw.example.test" }, "llm-gateway", "llm-gateway",
   "llm-gateway-local-ca", "llm-gateway-tls", "gw.example.test"],
].each do |name, sets, release, full, issuer, secret, host = "k3s.orb.local"|
  test("ingress TLS: #{name}") do
    ing = render(sets, release: release).find("Ingress", full)
    assert_eq(ing.dig("metadata", "annotations"), { ISSUER_ANNOTATION => issuer, USAGES_ANNOTATION => USAGES },
              "annotations")
    assert(usages(ing).include?("server auth"), "#{USAGES_ANNOTATION} lacks server auth: #{usages(ing)}")
    assert_eq(ing.dig("spec", "tls"), [{ "hosts" => [host], "secretName" => secret }], "spec.tls")
    # The certificate's name is the name the rule matches.
    assert_eq(ing.dig("spec", "rules", 0, "host"), host, "rule host")
  end
end

test("ingress TLS: empty clusterIssuer keeps spec.tls without the cert-manager annotations") do
  ing = render({ "ingress.tls.clusterIssuer" => "" }).find("Ingress", "llm-gateway")
  assert_no_cert_manager_annotations(ing)
  assert_eq(ing.dig("spec", "tls"), [{ "hosts" => ["k3s.orb.local"], "secretName" => "llm-gateway-tls" }],
            "spec.tls")
end

test("ingress TLS: tls.enabled=false renders no spec.tls and no cert-manager annotations") do
  ing = render({ "ingress.tls.enabled" => false }).find("Ingress", "llm-gateway")
  assert(!ing["spec"].key?("tls"), "spec.tls rendered: #{ing.dig('spec', 'tls').inspect}")
  assert_no_cert_manager_annotations(ing)
  # Added: the HTTP rule itself is unchanged.
  assert_eq(ing.dig("spec", "rules", 0, "host"), "k3s.orb.local", "rule host")
  assert_eq(ingress_backends(ing).length, 2, "paths")
end

# Added: the usages keep the ones ingress-shim asks for by default, each exactly once.
test("ingress TLS: usages add server auth to ingress-shim's defaults") do
  list = usages(render.find("Ingress", "llm-gateway"))
  assert_eq(list.sort, ["digital signature", "key encipherment", "server auth"], "usages")
  assert_eq(list.uniq.length, list.length, "duplicate usages: #{list}")
end

test("render fails: ingress TLS on with an empty host") do
  _, err, status = helm_template({ "image.tag" => TAG, "ingress.host" => "" })
  assert(!status.success?, "helm template succeeded, want failure")
  assert(err.include?("ingress.tls.enabled needs ingress.host"), "stderr lacks the TLS host error:\n#{err.strip}")
end

# Added: with the Ingress off, TLS settings do not matter (an empty host must not fail the render).
test("no ingress and no TLS check when ingress.enabled=false") do
  m = render({ "ingress.enabled" => false, "ingress.host" => "" })
  assert(m.all("Ingress").empty?, "Ingress rendered: #{m.names.grep(/Ingress/)}")
end

test("no ingress when ingress.enabled=false") do
  m = render({ "ingress.enabled" => false })
  assert(m.all("Ingress").empty?, "Ingress rendered: #{m.names.grep(/Ingress/)}")
end

# 11. ConfigMap changes roll the pods.
def checksums(manifest)
  manifest.all("Deployment").map do |d|
    [d.dig("metadata", "name"), d.dig("spec", "template", "metadata", "annotations", "checksum/config")]
  end.to_h
end

test("checksum/config is stable for the same values") do
  a = checksums(render)
  assert_eq(a.length, 4, "Deployments")
  assert(a.values.all? { |v| v.to_s.match?(/\A\h{64}\z/) }, "not sha256 checksums: #{a}")
  assert_eq(checksums(render), a, "checksums of a second render")
end

[
  ["gateway.llmProvider", { "gateway.llmProvider" => "ollama" }],
  ["goApi.logLevel", { "goApi.logLevel" => "debug" }],
  ["aiWorker.shutdownTimeoutSeconds", { "aiWorker.shutdownTimeoutSeconds" => 30 }],
  ["database.host", { "database.host" => "pg.example" }],
].each do |name, sets|
  test("changing #{name} changes every Deployment's checksum/config") do
    before = checksums(render)
    after = checksums(render(sets))
    before.each do |dep, sum|
      assert(after[dep] != sum, "#{dep}: checksum/config unchanged (#{sum})")
    end
  end
end

# 12. CloudNativePG manifests (not templated).
def load_postgres(file)
  path = File.join(POSTGRES, file)
  docs = YAML.load_stream(File.read(path), filename: path).compact
  assert(!docs.empty?, "#{file}: no documents")
  docs
rescue Psych::SyntaxError => e
  raise Failure, "#{file}: #{e.message}"
end

test("postgres manifests parse") do
  files = Dir.children(POSTGRES).grep(/\.ya?ml\z/).sort
  assert_eq(files, %w[cluster.yaml image-catalog.yaml], "files")
  files.each do |f|
    load_postgres(f).each do |d|
      assert(d["apiVersion"] && d["kind"] && d.dig("metadata", "name"), "#{f}: object without apiVersion/kind/name")
    end
  end
end

test("cluster: managed roles log in, join db_connect and use their own secret") do
  cluster = load_postgres("cluster.yaml").find { |d| d["kind"] == "Cluster" } || raise(Failure, "no Cluster")
  roles = cluster.dig("spec", "managed", "roles") || []
  assert_eq(roles.map { |r| r["name"] }.sort, %w[ai_service ai_worker app_service gateway_service], "roles")
  roles.each do |r|
    assert_eq(r["login"], true, "#{r['name']} login")
    assert_eq(r["inRoles"], ["db_connect"], "#{r['name']} inRoles")
    assert_eq(r.dig("passwordSecret", "name"), "llm-gateway-db-#{r['name'].tr('_', '-')}", "#{r['name']} secret")
  end
end

test("cluster: migrator owns the database and the chart points at this cluster") do
  cluster = load_postgres("cluster.yaml").find { |d| d["kind"] == "Cluster" }
  initdb = cluster.dig("spec", "bootstrap", "initdb")
  assert_eq(initdb["owner"], "migrator", "initdb owner")
  assert_eq(initdb.dig("secret", "name"), "llm-gateway-db-migrator", "initdb secret")
  # Added: the chart defaults name this cluster's read-write Service, database and Secrets.
  values = YAML.safe_load(File.read(File.join(CHART, "values.yaml")))
  db = values["database"]
  assert_eq(db["host"], "#{cluster.dig('metadata', 'name')}-rw", "values database.host")
  assert_eq(db["name"], initdb["database"], "values database.name")
  assert_eq(db.dig("secrets", "migrator"), initdb.dig("secret", "name"), "values database.secrets.migrator")
  gw = cluster.dig("spec", "managed", "roles").find { |r| r["name"] == "gateway_service" }
  assert_eq(db.dig("secrets", "gatewayService"), gw.dig("passwordSecret", "name"),
            "values database.secrets.gatewayService")
  worker = cluster.dig("spec", "managed", "roles").find { |r| r["name"] == "ai_worker" }
  assert_eq(db.dig("secrets", "aiWorker"), worker.dig("passwordSecret", "name"), "values database.secrets.aiWorker")
end

test("cluster: bootstrap SQL closes the database to PUBLIC and opens it to db_connect only") do
  cluster = load_postgres("cluster.yaml").find { |d| d["kind"] == "Cluster" }
  initdb = cluster.dig("spec", "bootstrap", "initdb")
  db = initdb["database"]
  sql = (initdb["postInitApplicationSQL"] || []).map { |s| s.strip.sub(/;\z/, "").squeeze(" ") }
  index = lambda do |pattern|
    sql.index { |s| s.match?(pattern) } || raise(Failure, "no statement matching #{pattern.inspect} in #{sql}")
  end
  index.call(/\AREVOKE ALL ON DATABASE #{db} FROM PUBLIC\z/i)
  create = index.call(/\ACREATE ROLE db_connect( |\z)/i)
  assert(sql[create].match?(/\bNOLOGIN\b/i), "db_connect can log in: #{sql[create]}")
  grant = index.call(/\AGRANT CONNECT ON DATABASE #{db} TO db_connect\z/i)
  assert(create < grant, "GRANT CONNECT (#{grant}) runs before CREATE ROLE db_connect (#{create}): #{sql}")
  # The extensions come from the Database resource, which mounts pgvector's image volume.
  ext = sql.grep(/CREATE EXTENSION/i)
  assert(ext.empty?, "CREATE EXTENSION in postInitApplicationSQL: #{ext}")
end

test("database resource: same database, owner and namespace as the cluster, kept on delete") do
  docs = load_postgres("cluster.yaml")
  cluster = docs.find { |d| d["kind"] == "Cluster" }
  initdb = cluster.dig("spec", "bootstrap", "initdb")
  dbs = docs.select { |d| d["kind"] == "Database" }
  assert_eq(dbs.length, 1, "Database objects")
  db = dbs.first
  assert_eq(db["apiVersion"], "postgresql.cnpg.io/v1", "apiVersion")
  assert_eq(db.dig("metadata", "name"), "llm-gateway-db-llm-gateway", "name")
  assert(!db.dig("metadata", "namespace").to_s.empty?, "Database has no namespace")
  assert_eq(db.dig("metadata", "namespace"), cluster.dig("metadata", "namespace"), "namespace")
  spec = db["spec"]
  assert_eq(spec.dig("cluster", "name"), cluster.dig("metadata", "name"), "spec.cluster.name")
  assert_eq(spec["name"], initdb["database"], "spec.name")
  assert_eq(spec["owner"], initdb["owner"], "spec.owner")
  assert_eq(spec["databaseReclaimPolicy"], "retain", "databaseReclaimPolicy")
  exts = spec["extensions"] || []
  assert_eq(exts.map { |e| e["name"] }.sort, %w[citext vector], "extensions")
  # Added: neither extension is marked for removal.
  exts.each do |e|
    assert([nil, "present"].include?(e["ensure"]), "extension #{e['name']} has ensure #{e['ensure'].inspect}")
  end
end

# Added: the catalog the Cluster references has its major version and extensions, by digest.
test("image catalog serves the cluster's major version and extensions") do
  cluster = load_postgres("cluster.yaml").find { |d| d["kind"] == "Cluster" }
  ref = cluster.dig("spec", "imageCatalogRef")
  catalog = load_postgres("image-catalog.yaml").find { |d| d["kind"] == ref["kind"] } ||
            raise(Failure, "no #{ref['kind']} in image-catalog.yaml")
  assert_eq(catalog.dig("metadata", "name"), ref["name"], "catalog name")
  entry = catalog.dig("spec", "images").find { |i| i["major"] == ref["major"] }
  assert(entry, "catalog has no image for major #{ref['major']}")
  assert(entry["image"].include?("@sha256:"), "operand image not pinned by digest: #{entry['image']}")
  have = (entry["extensions"] || []).map { |e| [e["name"], e.dig("image", "reference")] }.to_h
  (cluster.dig("spec", "postgresql", "extensions") || []).each do |ext|
    assert(have.key?(ext["name"]), "catalog lacks extension #{ext['name']}")
    assert(have[ext["name"]].include?("@sha256:"), "#{ext['name']} not pinned by digest: #{have[ext['name']]}")
  end
end

# 13. cert-manager and Traefik manifests (not templated), applied by the runbook (ADR-018).
def load_manifest(rel_path)
  path = File.join(ROOT, rel_path)
  docs = YAML.load_stream(File.read(path), filename: path).compact
  assert(!docs.empty?, "#{rel_path}: no documents")
  docs
rescue Psych::SyntaxError => e
  raise Failure, "#{rel_path}: #{e.message}"
end

def object(docs, kind, name, where)
  docs.find { |d| d["kind"] == kind && d.dig("metadata", "name") == name } ||
    raise(Failure, "#{where}: no #{kind} #{name}")
end

# Seconds in a Go duration as cert-manager takes it ("8760h", "1h30m"); fails on anything else.
def go_duration(value)
  str = value.to_s
  parts = str.scan(/(\d+)([hms])/)
  assert(!parts.empty? && parts.map(&:join).join == str, "not a duration: #{value.inspect}")
  parts.sum { |n, unit| n.to_i * { "h" => 3600, "m" => 60, "s" => 1 }[unit] }
end

LOCAL_CA = "deploy/k8s/cert-manager/local-ca.yaml"
TRAEFIK = "deploy/k8s/traefik/helmchartconfig.yaml"

test("cert-manager and traefik manifests parse") do
  [LOCAL_CA, TRAEFIK].each do |f|
    load_manifest(f).each do |d|
      assert(d["apiVersion"] && d["kind"] && d.dig("metadata", "name"), "#{f}: object without apiVersion/kind/name")
    end
  end
end

test("local CA: self-signed issuer signs the CA certificate, the CA issuer uses its Secret") do
  docs = load_manifest(LOCAL_CA)
  assert_eq(docs.map { |d| "#{d['kind']}/#{d.dig('metadata', 'name')}" },
            %w[ClusterIssuer/llm-gateway-selfsigned Certificate/llm-gateway-local-ca ClusterIssuer/llm-gateway-local-ca],
            "objects")
  docs.each { |d| assert_eq(d["apiVersion"], "cert-manager.io/v1", "#{d['kind']} apiVersion") }
  selfsigned = object(docs, "ClusterIssuer", "llm-gateway-selfsigned", LOCAL_CA)
  assert_eq(selfsigned["spec"], { "selfSigned" => {} }, "self-signed issuer spec")
  cert = object(docs, "Certificate", "llm-gateway-local-ca", LOCAL_CA)
  # A ClusterIssuer reads its Secret from the cluster resource namespace (cert-manager).
  assert_eq(cert.dig("metadata", "namespace"), "cert-manager", "Certificate namespace")
  assert_eq(cert.dig("spec", "isCA"), true, "Certificate isCA")
  assert_eq(cert.dig("spec", "secretName"), "llm-gateway-local-ca", "Certificate secretName")
  # A renewal keeps the CA key, so the Ingress certificate verifies against the old and the
  # renewed CA certificate alike.
  assert_eq(cert.dig("spec", "privateKey", "rotationPolicy"), "Never", "Certificate privateKey.rotationPolicy")
  ref = cert.dig("spec", "issuerRef")
  assert_eq(ref, { "name" => "llm-gateway-selfsigned", "kind" => "ClusterIssuer", "group" => "cert-manager.io" },
            "Certificate issuerRef")
  object(docs, ref["kind"], ref["name"], LOCAL_CA)
  ca = object(docs, "ClusterIssuer", "llm-gateway-local-ca", LOCAL_CA)
  assert_eq(ca.dig("spec", "ca", "secretName"), cert.dig("spec", "secretName"), "CA issuer ca.secretName")
  # Added: the CA certificate is renewed before it ends.
  duration = go_duration(cert.dig("spec", "duration"))
  renew = go_duration(cert.dig("spec", "renewBefore"))
  assert(renew.positive? && renew < duration, "renewBefore #{renew}s is not within duration #{duration}s")
end

test("local CA: the chart's default clusterIssuer is the CA issuer") do
  values = YAML.safe_load(File.read(File.join(CHART, "values.yaml")))
  issuer = values.dig("ingress", "tls", "clusterIssuer")
  ca = object(load_manifest(LOCAL_CA), "ClusterIssuer", issuer.to_s, LOCAL_CA)
  assert(ca.dig("spec", "ca"), "ClusterIssuer #{issuer} is not a CA issuer: #{ca['spec'].inspect}")
end

test("traefik: HelmChartConfig redirects web to websecure over https, permanently") do
  docs = load_manifest(TRAEFIK)
  assert_eq(docs.length, 1, "documents")
  cfg = docs.first
  assert_eq([cfg["apiVersion"], cfg["kind"]], ["helm.cattle.io/v1", "HelmChartConfig"], "apiVersion/kind")
  # k3s merges a HelmChartConfig only with the same name and namespace as its bundled chart.
  assert_eq([cfg.dig("metadata", "name"), cfg.dig("metadata", "namespace")], %w[traefik kube-system], "name/namespace")
  content = cfg.dig("spec", "valuesContent")
  assert(content.is_a?(String), "valuesContent is not a string: #{content.inspect}")
  begin
    values = YAML.safe_load(content)
  rescue Psych::SyntaxError => e
    raise Failure, "valuesContent: #{e.message}"
  end
  assert_eq(values.dig("ports", "web", "http", "redirections", "entryPoint"),
            { "to" => "websecure", "scheme" => "https", "permanent" => true }, "web redirection")
end

if $failures.positive?
  puts "#{$failures} failed"
  exit 1
end
puts "all passed"
