package tts

// trustedClientToken is the fixed client id the Edge browser's read-aloud
// feature sends; it is public (it ships in every Edge build and in edge-tts).
const trustedClientToken = "6A5AA1D4EAFF4E9FB37E23D68491D6F4" // #nosec G101 -- public constant every Edge install sends; gitleaks:allow
