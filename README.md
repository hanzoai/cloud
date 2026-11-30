# ARKHE-ZERO Offline Layer para HIP-1348 / Bounty #49

Complemento a PR #52. No reemplaza OIDC + Rekor. Cubre el fallo offline / air-gapped en edge y Termux.

## Que hace
1. Genera DID:key Ed25519 offline, sin OIDC.
2. Hashea artefacto con SHA-256 y lo firma local.
3. Emite attestation SLSA v1.2 en formato in-toto Statement.
4. Verifica tamper: si cambia 1 byte, rechaza.
5. Deja bundle sync_bundle.json en estado pending_rekor para anclar despues en Rekor / Cosign.

## Sello
ARKHE-ZERO | 51% Humano / 49% IA | Gobernanza algorítmica, propuesta, no coautoría legal

## Como verificar en Termux
    python3 arkhe_zero_offline.py --artifact prueba.txt --prompt "Genera artefacto de prueba" --decision "Yo decidí el contenido, revisé salida y aprobé firma"
    python3 arkhe_zero_offline.py --verify --artifact prueba.txt --attestation prueba.txt.arkhe.json
    echo "cambio" >> prueba.txt
    python3 arkhe_zero_offline.py --verify --artifact prueba.txt --attestation prueba.txt.arkhe.json

Resultado esperado: primera verificacion OK, segunda RECHAZADO por tamper.

## Mapeo SLSA
- DID:key -> predicate.runDetails.builder.id
- SHA-256 -> subject[0].digest.sha256
- arkhe-zero-offline/v1 -> predicate.buildDefinition.buildType
- Timestamp local marcado como no confiable hasta anclaje en Rekor.

## Nota legal
Indicio tecnico offline. No es constancia NOM-151. Requiere anclaje posterior.
