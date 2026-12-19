# Raport de securitate Bonuri Sync

| Nr. | Problemă | Remediere |
|---|---|---|
| 1 | Antetele de forwarding puteau influența identificarea clientului. | Serverul acceptă IP-ul din dreapta listei `X-Forwarded-For` doar de la un proxy pe loopback și normalizează adresa. |
| 2 | Tabelele de limitare creșteau fără plafon odată cu numărul de IP-uri și de tokenuri distincte. | Fiecare tabel are maximum 16.384 de intrări și eliberează periodic intrările inactive. La capacitate, cheile noi primesc `429`. |
| 3 | Cererile simultane, antetele mari și verificările obișnuite de sănătate puteau consuma resurse disproporționat. | Serverul limitează antetele la 16 KiB, admite opt cereri obișnuite simultan și cel mult două loturi de sincronizare. Healthcheck-ul are un slot separat și două secunde pentru PostgreSQL. |
| 4 | Cotele per vault permiteau consum agregat mare și un număr mare de fișiere mici. | Valorile implicite sunt 4 GiB de date contabilizate, 1.000 de vault-uri și 2.000 de bloburi per vault. PostgreSQL serializează înregistrările și creșterile de cotă în tranzacții. |
| 5 | Încărcările respinse puteau lăsa directoare per vault pe disc. | Fișierele temporare sunt scrise în directorul comun, iar directorul final se creează după verificarea vault-ului și a cotelor. Fiecare încărcare are un plafon de 32 MiB. |
| 6 | API-ul accepta date suplimentare după primul obiect JSON și putea returna căi interne în erorile de upload. | Decodorul cere sfârșitul cererii după un singur document JSON. Clientul primește un mesaj generic pentru erorile de stocare temporară. |
| 7 | Bloburile autentificate puteau rămâne în cache-ul browserului, iar Swagger putea persista autorizarea în browser sau încărca un pachet CDN cu versiune flotantă. | Răspunsurile API folosesc `no-store`. Swagger este implicit oprit și, când e activat, folosește resurse cu versiune și integritate fixate, o politică CSP și autorizare nepersistentă. |
| 8 | Fișierele de backup aveau permisiuni prea largi și un backup incomplet putea apărea cu numele final. | Scriptul aplică permisiuni restrictive, previne execuțiile suprapuse și publică backupul după scrierea tuturor fișierelor. Retenția elimină doar directoare cu nume de backup. |
| 9 | Configurația Compose accepta o parolă PostgreSQL implicită, publica HTTP pe toate interfețele și includea fișiere locale în contextul de build. | Parola devine obligatorie, portul este publicat pe loopback, contextul de build include doar fișierele necesare, iar containerul aplicației are rădăcina doar pentru citire și capabilitățile eliminate. |
| 10 | Procesul de producție avea acces la resurse de sistem de care serviciul nu are nevoie. | Unitatea systemd restrânge accesul la dispozitive, kernel și familii de socketuri, elimină capabilitățile și aplică `UMask=0077`. |

Pe Oracle, înregistrarea publică rămâne deschisă. Cotele totale măsoară datele contabilizate de aplicație. Spațiul consumat de WAL, indici, fișiere temporare și backupuri se monitorizează separat.

PostgreSQL 12.22 de pe Oracle găzduiește și bazele altor servicii. Versiunea a ajuns la finalul suportului comunitar, iar migrarea clusterului comun necesită o fereastră de mentenanță separată. [Anunțul PostgreSQL 12.22](https://www.postgresql.org/about/news/postgresql-172-166-1510-1415-1318-and-1222-released-2965/)

Backupul programat este online. PostgreSQL și bloburile pot surprinde momente diferite când serviciul primește scrieri. Pentru backupul de deploy, scrierile sunt oprite pe durata capturii.
