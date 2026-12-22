# SmartCart — Lista de Compras & Preços (Home Assistant Add-on)

Add-on para Home Assistant de **lista de compras inteligente em PWA** (Go + SQLite WAL), com histórico de preços por mercado, leitura de QR Code de NFC-e, previsão de reposição e suporte a múltiplas famílias (**multi-household**) com conformidade LGPD.

## Instalação em 1 clique no Home Assistant

[![Add repository to Home Assistant](https://my.home-assistant.io/badges/supervisor_add_addon_repository.svg)](https://my.home-assistant.io/redirect/supervisor_add_addon_repository/?repository_url=https%3A%2F%2Fgithub.com%2Fjhona1234-del%2Fsmartcart)

Ou adicione manualmente na Loja de Add-ons (`Configurações → Add-ons → Loja de Add-ons → ⋮ → Repositórios`):

```text
https://github.com/jhona1234-del/smartcart
```

## Recursos principais

- **Lista de compras compartilhada (PWA)** acessível pelo painel lateral do Home Assistant (**Ingress**) ou diretamente na porta `8096` / domínio externo.
- **Multi-família automático (`households`):** cada conta cria uma Casa com **código de convite único gerado automaticamente** (`invite_code`), aprovação de novos membros pelo responsável (`owner`) e rotação do código.
- **Histórico de preços e NFC-e:** acompanhe o mercado mais econômico, evolução de preço e gastos mensais.
- **Ciclo de duração e reposição:** identifica automaticamente itens próximos da hora de repor.
- **Privacidade & LGPD:** os dados ficam armazenados localmente no seu próprio Home Assistant (`/data/smartcart.db`), com exportação e exclusão de dados por usuário.
- **IA Gemini opcional:** configure sua própria `gemini_api_key` nas opções do add-on.

## Opções do Add-on

| Opção | Descrição |
| :--- | :--- |
| `gemini_api_key` | Chave opcional da API Google Gemini para recursos inteligentes. |
| `public_url` | URL HTTPS fixa opcional (ex.: Cloudflare Tunnel). Se vazio, o add-on pode subir túnel rápido automaticamente. |
| `notify_herbie_url` | Notifica atualizações de link HTTPS via endpoint compatível (`herbie_api_url`), opcional. |
| `herbie_target` | Destinatário padrão da notificação (`todos`). |
| `herbie_api_url` | URL opcional do endpoint de notificação (ex.: IABoT). |
