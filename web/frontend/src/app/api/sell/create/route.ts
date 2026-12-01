import { NextRequest, NextResponse } from 'next/server';
import { SellClient } from '@/lib/services/sell';
import { rejectCrossOrigin } from '@/lib/middleware/origin-check';
import {
  normalizeSellToken,
  resolveSellAsset,
} from '@/lib/services/sell-assets';
import type { ServiceOfferType } from '@/types/sell';
import { parseCreateSellRequest } from '@/lib/sell/create-request';
import { k8sErrorStatus } from '@/lib/services/k8s-errors';

export const runtime = 'nodejs';
export const dynamic = 'force-dynamic';

const ALLOWED_NAMESPACES = new Set<string>(['demo', 'llm']);
const ALLOWED_NAMESPACE_PATTERNS = [/^agent-[a-z0-9-]+$/];

const FORBIDDEN_SERVICES = new Set<string>([
  'kubernetes',
  'kube-dns',
  'remote-signer',
  'web3signer',
  'x402-buyer',
  'x402-verifier',
  'job-broker',
  'obol-frontend',
  'charon',
  'charon-cluster',
  'charon-relay',
  'dv-pod',
  'ethereum-beacon',
  'ethereum-metrics',
]);

const FORBIDDEN_SERVICE_TOKENS = [
  'validator',
  'signer',
  'keystore',
  'charon',
  'dv-pod',
  'x402-buyer',
];

const FORBIDDEN_PORTS = new Set<number>([
  3600, 3610, 3620, 3630, 3640, 5051, 5052, 5054, 5062, 6443, 7500, 8545, 8546,
  8551, 9000, 9001, 10250, 30303,
]);

function isAllowedNamespace(ns: string): boolean {
  if (ALLOWED_NAMESPACES.has(ns)) return true;
  return ALLOWED_NAMESPACE_PATTERNS.some(re => re.test(ns));
}

function isForbiddenUpstream(service: string, port: number): string | null {
  const lower = service.toLowerCase();
  if (FORBIDDEN_SERVICES.has(lower)) {
    return `Upstream service "${service}" is protected and cannot be exposed`;
  }
  for (const token of FORBIDDEN_SERVICE_TOKENS) {
    if (lower.includes(token)) {
      return `Upstream service "${service}" is a protected ${token} workload`;
    }
  }
  if (FORBIDDEN_PORTS.has(port)) {
    return `Upstream port ${port} is a protected internal port and cannot be exposed`;
  }
  return null;
}

/**
 * POST /api/sell/create
 * Creates a ServiceOffer CR via the Kubernetes API.
 *
 * Full UI parity gaps: obol-stack `plans/frontend-sell-ui-gaps.md`.
 */
export async function POST(request: NextRequest) {
  const csrfReject = rejectCrossOrigin(request);
  if (csrfReject) return csrfReject;

  let raw: unknown;
  try {
    raw = await request.json();
  } catch {
    return NextResponse.json({ error: 'invalid JSON body' }, { status: 400 });
  }

  const parsed = parseCreateSellRequest(raw);
  if (!parsed.ok) {
    return NextResponse.json({ error: parsed.error }, { status: 400 });
  }

  const {
    name,
    namespace,
    type,
    wallet,
    chain,
    token,
    pricePerRequest,
    upstream,
    port,
    healthPath,
    model,
    agentRef,
    skills,
    description,
  } = parsed.value;

  try {
    const serviceType = normalizeServiceOfferType(type);

    if (serviceType === 'inference' && !model) {
      return NextResponse.json(
        { error: 'Missing required field for inference listings: model' },
        { status: 400 }
      );
    }

    if (serviceType === 'agent') {
      const refName = agentRef?.name ?? name;
      const refNs = agentRef?.namespace ?? `agent-${refName}`;
      if (!refName || !refNs) {
        return NextResponse.json(
          { error: 'Missing agentRef for agent listings' },
          { status: 400 }
        );
      }
    }

    const isInference = serviceType === 'inference';
    const isAgent = serviceType === 'agent';
    const targetNamespace =
      namespace || (isAgent ? `agent-${agentRef?.name ?? name}` : 'llm');

    if (!isAllowedNamespace(targetNamespace)) {
      return NextResponse.json(
        {
          error: `Namespace "${targetNamespace}" is not allowed (allowed: demo, llm, agent-*).`,
        },
        { status: 400 }
      );
    }

    const effectiveUpstream = isAgent
      ? undefined
      : isInference
        ? name
        : upstream || 'litellm';
    const effectivePort = isAgent
      ? undefined
      : isInference
        ? 8402
        : port || 4000;

    if (effectiveUpstream && effectivePort !== undefined) {
      const forbiddenReason = isForbiddenUpstream(
        effectiveUpstream,
        effectivePort
      );
      if (forbiddenReason) {
        return NextResponse.json({ error: forbiddenReason }, { status: 400 });
      }
    }

    const isLiteLLMHttp =
      serviceType === 'http' &&
      effectiveUpstream?.toLowerCase() === 'litellm';
    if (isLiteLLMHttp && !model) {
      return NextResponse.json(
        { error: 'Missing required field for LiteLLM HTTP listings: model' },
        { status: 400 }
      );
    }

    if (isAgent) {
      const refNs = agentRef?.namespace ?? targetNamespace;
      if (refNs !== targetNamespace) {
        return NextResponse.json(
          { error: 'agentRef.namespace must match target namespace' },
          { status: 400 }
        );
      }
    }

    const client = new SellClient();
    const paymentToken = normalizeSellToken(token);
    const { asset, error } = resolveSellAsset(chain, paymentToken);
    if (error) {
      return NextResponse.json({ error }, { status: 400 });
    }

    await client.createServiceOffer({
      name,
      namespace: targetNamespace,
      type: serviceType,
      wallet,
      chain,
      token: paymentToken,
      asset,
      pricePerRequest,
      model: isInference || isLiteLLMHttp ? model : undefined,
      modelRuntime: isLiteLLMHttp ? 'litellm' : undefined,
      agentRef: isAgent
        ? {
            name: agentRef?.name ?? name,
            namespace: agentRef?.namespace ?? targetNamespace,
          }
        : undefined,
      skills: isAgent ? skills : undefined,
      description: isAgent && description ? description : undefined,
      upstream: effectiveUpstream,
      port: effectivePort,
      healthPath: isAgent
        ? undefined
        : isInference
          ? '/health'
          : healthPath || '/health/readiness',
    });

    return NextResponse.json({
      success: true,
      name,
      namespace: targetNamespace,
      type: serviceType,
    });
  } catch (error: unknown) {
    console.error('[Sell Create] Error:', error);

    if (k8sErrorStatus(error) === 409) {
      return NextResponse.json(
        { error: `ServiceOffer "${name}" already exists` },
        { status: 409 }
      );
    }

    return NextResponse.json(
      {
        error:
          error instanceof Error && error.message
            ? error.message
            : 'Failed to create ServiceOffer',
      },
      { status: 500 }
    );
  }
}

function normalizeServiceOfferType(value: unknown): ServiceOfferType {
  return value === 'inference' || value === 'agent' || value === 'fine-tuning'
    ? value
    : 'http';
}
