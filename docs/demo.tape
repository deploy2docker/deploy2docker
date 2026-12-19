# Records docs/demo.gif with https://github.com/charmbracelet/vhs
#
# Setup, in an empty folder with compose.yaml (nginx:1.27-alpine web on
# port 8080, postgres:17-alpine db with a pgdata volume), the same file
# without the db as compose-nodb.yaml (and nginx:1.28-alpine), and the
# d2d-policy.yaml shown in the GIF. Deploy it once (d2d deploy), then:
#
#   D2D_HOST=local vhs demo.tape

Output demo.gif
Set Shell "bash"
Set FontSize 15
Set Width 1260
Set Height 640
Set Padding 18
Set TypingSpeed 35ms
Set Theme "Catppuccin Mocha"

Hide
Type "PS1='\[\e[1;32m\]$ \[\e[0m\]'; clear"
Enter
Sleep 500ms
Show

Type "# The policy says what an AI agent may do on its own"
Enter
Type "cat d2d-policy.yaml"
Enter
Sleep 3s

Type "# An image bump is allowed automatically"
Enter
Type "sed -i 's/nginx:1.27/nginx:1.28/' compose.yaml && d2d deploy"
Enter
Sleep 9s

Type "clear"
Enter
Type "# Dropping the database volume never is, whoever asks"
Enter
Type "d2d -f compose-nodb.yaml plan --prune-volumes"
Enter
Sleep 5s

Type "# Something wrong after a deploy? One command back"
Enter
Type "d2d rollback"
Enter
Sleep 8s
Type "d2d status"
Enter
Sleep 4s
