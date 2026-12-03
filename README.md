# ARKHE-ZERO Offline Layer para HIP-1348 / Bounty #49

Complemento a #52. No reemplaza OIDC + Rekor. Cubre el fallo offline / air-gapped en edge y Termux.

Nivel SLSA: Build L1 offline. Provenance existe, sin autenticar hasta anclaje en Rekor. No se reclama L2 ni L3.

## Que hace
1. Genera DID:key Ed25519 offline, sin OIDC.
2. Hashea artefacto con SHA-256 y lo firma local.
3. Emite attestation SLSA v1.2 en formato in-toto Statement, con externalParameters hasheados.
4. Verifica contra expected.json: builder, buildType y parametros desconocidos hacen fallar, como pide SLSA v1.2.
5. Deja bundle sync_bundle.json en estado pending_rekor para anclar despues en Rekor / Cosign, con envoltura DSSE en cloud.

## Sello
ARKHE-ZERO | 51% Humano / 49% IA | Gobernanza algorítmica, propuesta, no coautoría legal

## Como verificar en Termux
    python3 arkhe_zero_offline.py --artifact prueba.txt --prompt "Genera artefacto de prueba" --decision "Yo decidí el contenido, revisé salida y aprobé firma"
    python3 arkhe_zero_offline.py --verify --artifact prueba.txt --attestation prueba.txt.arkhe.json

## Nota legal
Indicio tecnico offline. No es constancia NOM-151. Requiere anclaje posterior.
