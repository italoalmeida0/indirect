/**
 * Ephemeral end-to-end transport encryption for Secrets vault RPCs between
 * browser and daemon (`ECDH P-256` + `SHA-256` + `AES-256-GCM`) using native
 * Web Crypto (`crypto.subtle`) with zero external dependencies.
 *
 * The disposable keypair lives only in memory for the current transport session
 * and is discarded on lock, reset, disconnect, or host switch so intermediate
 * relays never observe plaintext vault passwords or secret values.
 */

const TRANSPORT_KDF_PREFIX = "indirect-secrets-transport-v1:";
const TRANSPORT_AAD_PREFIX = "indirect-secrets-rpc-v1:";
const NONCE_BYTES = 12;

interface EphemeralSecretsKeypair {
  privateKey: CryptoKey;
  publicKeyBase64: string;
}

interface SealedEnvelope {
  nonce: string;
  ciphertext: string;
}

export function supportsSealedSecretsTransport(): boolean {
  const subtle = globalThis.crypto?.subtle;
  return Boolean(
    subtle &&
      typeof subtle.generateKey === "function" &&
      typeof subtle.exportKey === "function" &&
      typeof subtle.importKey === "function" &&
      typeof subtle.deriveBits === "function" &&
      typeof subtle.digest === "function" &&
      typeof subtle.encrypt === "function" &&
      typeof subtle.decrypt === "function" &&
      typeof globalThis.crypto?.getRandomValues === "function",
  );
}

function bytesToBase64(bytes: Uint8Array): string {
  let binary = "";
  const chunk = 0x8000;
  for (let i = 0; i < bytes.length; i += chunk) {
    binary += String.fromCharCode(...bytes.subarray(i, i + chunk));
  }
  return btoa(binary);
}

function base64ToBytes(b64: string): Uint8Array<ArrayBuffer> {
  const binary = atob(b64);
  const out = new Uint8Array(new ArrayBuffer(binary.length));
  for (let i = 0; i < binary.length; i++) {
    out[i] = binary.charCodeAt(i);
  }
  return out;
}

function utf8Bytes(text: string): Uint8Array<ArrayBuffer> {
  const encoded = new TextEncoder().encode(text);
  const out = new Uint8Array(new ArrayBuffer(encoded.byteLength));
  out.set(encoded);
  return out;
}

export async function createEphemeralSecretsKeypair(): Promise<EphemeralSecretsKeypair> {
  const kp = await globalThis.crypto.subtle.generateKey(
    { name: "ECDH", namedCurve: "P-256" },
    false,
    ["deriveBits"],
  );
  const rawPub = new Uint8Array(await globalThis.crypto.subtle.exportKey("raw", kp.publicKey));
  return {
    privateKey: kp.privateKey,
    publicKeyBase64: bytesToBase64(rawPub),
  };
}

export async function deriveSecretsTransportKey(
  clientPrivateKey: CryptoKey,
  peerPublicKeyBase64: string,
  exchangeId: string,
): Promise<CryptoKey> {
  const peerRaw = base64ToBytes(peerPublicKeyBase64);
  const peerKey = await globalThis.crypto.subtle.importKey(
    "raw",
    peerRaw,
    { name: "ECDH", namedCurve: "P-256" },
    false,
    [],
  );
  const sharedBits = await globalThis.crypto.subtle.deriveBits(
    { name: "ECDH", public: peerKey },
    clientPrivateKey,
    256,
  );
  const sharedBytes = new Uint8Array(sharedBits);
  const prefixBytes = utf8Bytes(`${TRANSPORT_KDF_PREFIX}${exchangeId}:`);
  const material = new Uint8Array(new ArrayBuffer(prefixBytes.byteLength + sharedBytes.byteLength));
  material.set(prefixBytes, 0);
  material.set(sharedBytes, prefixBytes.byteLength);
  sharedBytes.fill(0);
  try {
    const derived = await globalThis.crypto.subtle.digest("SHA-256", material);
    return await globalThis.crypto.subtle.importKey(
      "raw",
      derived,
      { name: "AES-GCM" },
      false,
      ["encrypt", "decrypt"],
    );
  } finally {
    material.fill(0);
  }
}

export async function sealSecretsPayload(
  key: CryptoKey,
  exchangeId: string,
  direction: "c2d" | "d2c",
  payload: unknown,
): Promise<SealedEnvelope> {
  const nonce = new Uint8Array(new ArrayBuffer(NONCE_BYTES));
  globalThis.crypto.getRandomValues(nonce);
  const aad = utf8Bytes(`${TRANSPORT_AAD_PREFIX}${exchangeId}:${direction}`);
  const plain = utf8Bytes(JSON.stringify(payload));
  try {
    const encrypted = await globalThis.crypto.subtle.encrypt(
      { name: "AES-GCM", iv: nonce, additionalData: aad },
      key,
      plain,
    );
    return {
      nonce: bytesToBase64(nonce),
      ciphertext: bytesToBase64(new Uint8Array(encrypted)),
    };
  } finally {
    plain.fill(0);
  }
}

export async function openSecretsPayload<T = unknown>(
  key: CryptoKey,
  exchangeId: string,
  direction: "c2d" | "d2c",
  nonceBase64: string,
  ciphertextBase64: string,
): Promise<T> {
  const nonce = base64ToBytes(nonceBase64);
  const ciphertext = base64ToBytes(ciphertextBase64);
  const aad = utf8Bytes(`${TRANSPORT_AAD_PREFIX}${exchangeId}:${direction}`);
  const decrypted = await globalThis.crypto.subtle.decrypt(
    { name: "AES-GCM", iv: nonce, additionalData: aad },
    key,
    ciphertext,
  );
  const plainBytes = new Uint8Array(decrypted);
  try {
    const text = new TextDecoder().decode(plainBytes);
    return JSON.parse(text) as T;
  } finally {
    plainBytes.fill(0);
  }
}
