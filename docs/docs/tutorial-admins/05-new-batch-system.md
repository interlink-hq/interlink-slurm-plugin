---
sidebar_position: 5
---

# Guida di sviluppo per un nuovo batch system

Questa guida descrive come aggiungere un backend per un nuovo scheduler
(per esempio PBS o LSF) al plugin. L’obiettivo è condividere il comportamento
comune dei pod senza nascondere le differenze di submission, allocazione e
monitoraggio proprie di ogni scheduler.

## Confini tra SDK e backend

Il package `pkg/batchsystem` contiene interfacce HTTP per le singole operazioni
e utility riusabili. Il backend traduce le richieste InterLink in operazioni
dello scheduler e implementa i relativi handler:

| Interfaccia | Endpoint |
| --- | --- |
| `batchsystem.Creator` | `/create` |
| `batchsystem.PodGroupCreator` | `/createPodGroup` |
| `batchsystem.Deleter` | `/delete` |
| `batchsystem.StatusProvider` | `/status` |
| `batchsystem.LogProvider` | `/getLogs` |
| `batchsystem.SystemInfoProvider` | `/system-info` |
| `batchsystem.Initializer` | inizializzazione del backend |

`batchsystem.Operations` combina gli handler HTTP; `batchsystem.Backend`
aggiunge l’inizializzazione. `batchsystem.System` è l’interfaccia precedente,
che richiede `Initialize` e `RegisterRoutes`. Per montare un backend composto
dagli handler per-operazione si possono usare `batchsystem.RegisterRoutes` o
le funzioni di registrazione individuali.

Un backend deve conservare le proprie responsabilità di scheduler:

- invio e cancellazione dei job e interpretazione delle risposte del comando;
- traduzione di CPU, memoria, GPU, code, partizioni e vincoli;
- identificazione del nodo e aggiornamento dello stato dai dati dello scheduler;
- semantica delle allocazioni multi-nodo e degli eventuali gruppi di pod.

La registrazione per-operazione non richiede di spostare queste logiche
all’interno dell’SDK. La route `/createPodGroup` implementa la creazione in una
sola richiesta di un gruppo completo; `/create` può invece ricevere i membri
uno alla volta. Un backend che non supporta la creazione per gruppi deve
rispondere in modo esplicito, non simulare una submission atomica.

## Utility condivise

### Comandi e argomenti Kubernetes

`batchsystem.ExpandContainerArgs(args, env)` applica la sostituzione
Kubernetes `$(VAR)` e `$$` a `command` e `args`. I riferimenti a variabili non
risolti restano invariati. I valori `ValueFrom` devono essere già stati
risolti dal chiamante.

### Ambiente del container

`batchsystem.VisitContainerEnvironment(data, container, warn, visit)` visita le
variabili `envFrom` (Secret e ConfigMap) nell’ordine dichiarato, poi le
variabili `env`. Questo conserva la precedenza Kubernetes: un `env` esplicito
può sovrascrivere una variabile omonima proveniente da `envFrom`. Il backend
fornisce `visit` per codificare e scrivere ogni voce nel formato richiesto dal
runtime; usa `warn` per ricevere avvisi su sorgenti opzionali mancanti o dati
non disponibili. Gli errori delle sorgenti obbligatorie e del callback vengono
restituiti.

### Script Bash per i container

Per un backend basato su script Bash, `batchsystem.BashContainerFunctions`
definisce il ciclo di vita comune dei container, `BashContainerCommand`
compone il comando e `BashContainerWait` attende i processi e determina
l’exit status aggregato. Impostare `workingPath` prima di usare i frammenti.

Questi helper richiedono Bash senza `errexit` o `nounset`; scrivono gli status
delle applicazioni durante l’attesa in ordine di avvio. Il percorso di lavoro
non deve contenere spazi o caratteri glob. Validare i nomi dei container.
I token runtime passati a `BashContainerCommand` devono essere parole shell
fidate e già quotate, non operatori o assegnazioni; usare un eseguibile come
`env` o `bash -c` quando servono. I valori Kubernetes di `command` e `args`
sono quotati come argomenti letterali.

I file status prodotti dagli helper possono essere letti con
`batchsystem.ReadContainerExitCode(path, containerName)`. Se nessun file è
presente, la funzione restituisce `found=false` senza crearne uno.

Gli helper non generano direttive dello scheduler, non inviano job e non
implementano allocazioni gang: queste funzionalità restano nel backend.

## Integrazione e verifica

1. Implementare `Initialize(context.Context)` per preparare directory,
   persistenza e risorse condivise. Restituire gli errori di inizializzazione.
2. Implementare gli handler delle operazioni supportate e registrare le route
   con `batchsystem.RegisterCreate`, `RegisterStatus`, `RegisterDelete` e le
   altre funzioni necessarie. Usare `batchsystem.RegisterRoutes` quando il
   backend implementa tutte le interfacce `Operations`.
3. Tenere stato e identificativi dei job nel backend; garantire che creazione,
   status, log e cancellazione usino lo stesso mapping persistente, compreso
   dopo un riavvio.
4. Aggiungere test unitari per ogni route supportata, inclusi errori di
   submission, status di job terminati, log mancanti e richieste ripetute.
   Per i gruppi, verificare che una richiesta completa produca una sola
   allocazione e che `/create` incrementale non sottometta prima del quorum.
5. Verificare il backend con:

   ```bash
   go test ./pkg/batchsystem ./pkg/<nuovo-backend>
   go test ./...
   go build ./...
   go vet ./...
   ```

Al momento `cmd/main.go` istanzia direttamente `slurm.SidecarHandler`: il
supporto SDK per i singoli handler non aggiunge da solo selezione dinamica del
backend. La configurazione e la selezione del nuovo scheduler vanno integrate
separatamente nell’entrypoint.
