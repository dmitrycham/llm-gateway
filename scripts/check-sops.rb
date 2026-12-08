#!/usr/bin/env ruby
# frozen_string_literal: true

# Fails when a Kubernetes Secret under deploy/k8s could reach git unencrypted (ADR-018):
# - every file in deploy/k8s/secrets must be <name>.sops.yaml, carry sops metadata with an age
#   recipient and a MAC, and hold only SOPS-encrypted values under data and stringData;
# - a Secret anywhere else under deploy/k8s fails, encrypted or not: Secrets live in one place.
#   YAML and JSON files are read (`kubectl ... -o json` writes the latter). Helm templates are Go
#   templates, not YAML: a plain `kind: Secret` line in a .yaml/.yml/.json file in a templates/
#   directory fails (the chart creates no Secret; one added later must be decided on). A guard
#   against mistakes, not a parser: a quoted key, a templated kind or a .tpl file gets past it.
# - a duplicate key fails: the YAML loader keeps the last value, so `password: plain` followed
#   by `password: ENC[...]` would otherwise pass with the plain line still in the file.
# Usage: scripts/check-sops.rb [ROOT] (default: the repository root). Ruby 2.6 and later.

require "date"
require "yaml"

ROOT = File.expand_path(ARGV[0] || File.join(__dir__, ".."))
K8S = File.join(ROOT, "deploy/k8s")
SECRETS = File.join(K8S, "secrets")
# sops writes every encrypted value as ENC[AES256_GCM,data:...,iv:...,tag:...,type:...].
ENCRYPTED = /\AENC\[AES256_GCM,data:[^,]*,iv:[^,]+,tag:[^,]+,type:[a-z]+\]\z/.freeze

def rel(path)
  path.sub("#{ROOT}/", "")
end

class DuplicateKey < StandardError; end

# Every mapping with kind Secret at any depth: `kubectl get secrets -o yaml` (or -o json)
# writes a kind List with the Secrets under items, and other wrappers nest them too.
def secrets_in(node)
  case node
  when Hash
    own = node["kind"] == "Secret" ? [node] : []
    own + node.values.flat_map { |v| secrets_in(v) }
  when Array then node.flat_map { |v| secrets_in(v) }
  else []
  end
end

# Raises DuplicateKey for a mapping that repeats a scalar key, anywhere in the node tree.
def check_duplicate_keys(node, path = "")
  if node.is_a?(Psych::Nodes::Mapping)
    seen = {}
    node.children.each_slice(2) do |key, value|
      name = key.is_a?(Psych::Nodes::Scalar) ? key.value : key.class.name
      raise DuplicateKey, "duplicate key #{path}#{name}" if seen[name]

      seen[name] = true
      check_duplicate_keys(value, "#{path}#{name}.")
    end
  else
    (node.children || []).each { |child| check_duplicate_keys(child, path) }
  end
end

# Ruby 2.6 (Psych 3) has no safe multi-document load: split the stream, re-emit each document
# on its own (a node only emits inside a stream) and safe_load it.
def load_docs(path)
  Psych.parse_stream(File.read(path)).children.map do |doc|
    check_duplicate_keys(doc)
    stream = Psych::Nodes::Stream.new
    stream.children << doc
    Psych.safe_load(stream.to_yaml, permitted_classes: [Date, Time], aliases: false)
  end
end

# Leaves of a data/stringData tree that are not encrypted, as "key.path" strings.
def plain_leaves(node, path)
  case node
  when Hash then node.flat_map { |k, v| plain_leaves(v, "#{path}.#{k}") }
  when Array then node.each_with_index.flat_map { |v, i| plain_leaves(v, "#{path}[#{i}]") }
  else node.is_a?(String) && ENCRYPTED.match?(node) ? [] : [path]
  end
end

def check_sops_file(path, docs)
  errors = []
  errors << "#{rel(path)}: one document expected, got #{docs.length}" unless docs.length == 1
  docs.each do |doc|
    next errors << "#{rel(path)}: not a mapping" unless doc.is_a?(Hash)

    meta = doc["sops"]
    unless meta.is_a?(Hash) && meta["mac"].is_a?(String) && ENCRYPTED.match?(meta["mac"])
      errors << "#{rel(path)}: no sops metadata with an encrypted mac (run it through sops encrypt)"
    end
    age = meta.is_a?(Hash) ? meta["age"] : nil
    unless age.is_a?(Array) && !age.empty? && age.all? { |r| r.is_a?(Hash) && r["recipient"].to_s.start_with?("age1") }
      errors << "#{rel(path)}: no age recipient in the sops metadata"
    end
    payload = %w[data stringData].select { |k| doc.key?(k) }
    errors << "#{rel(path)}: no data or stringData" if payload.empty?
    payload.each do |k|
      plain_leaves(doc[k], k).each { |leaf| errors << "#{rel(path)}: #{leaf} is not encrypted" }
    end
  end
  errors
end

errors = []

if Dir.exist?(SECRETS)
  Dir.children(SECRETS).sort.each do |name|
    path = File.join(SECRETS, name)
    unless name.end_with?(".sops.yaml") && File.file?(path)
      errors << "#{rel(path)}: only <name>.sops.yaml files belong in #{rel(SECRETS)}"
      next
    end
    begin
      errors.concat(check_sops_file(path, load_docs(path)))
    rescue Psych::Exception, DuplicateKey => e
      errors << "#{rel(path)}: #{e.message}"
    end
  end
end

SECRET_KIND_LINE = /^\s*kind:\s*["']?Secret["']?\s*(#.*)?$/.freeze

Dir.glob(File.join(K8S, "**", "*.{yaml,yml,json}")).sort.each do |path|
  next if path.start_with?("#{SECRETS}/")

  if path.split(File::SEPARATOR).include?("templates")
    if File.foreach(path).any? { |line| SECRET_KIND_LINE.match?(line) }
      errors << "#{rel(path)}: a Secret in a Helm template; Secrets live in #{rel(SECRETS)}"
    end
    next
  end

  begin
    docs = load_docs(path)
  rescue Psych::Exception, DuplicateKey => e
    errors << "#{rel(path)}: #{e.message}"
    next
  end
  docs.each do |doc|
    secrets_in(doc).each do |secret|
      errors << "#{rel(path)}: Secret #{secret.dig('metadata', 'name')} outside #{rel(SECRETS)}"
    end
  end
end

if errors.empty?
  puts "check-sops: ok"
else
  warn errors.map { |e| "check-sops: #{e}" }
  exit 1
end
